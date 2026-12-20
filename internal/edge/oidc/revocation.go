package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/store"
)

// A revocation lives revocationRetention, longer than rauthy's longest client token (86400 s), and a failed read-back is
// tried again no sooner than readBackRetry after it (ADR-0377 Decisions 4 and 7).
const (
	revocationRetention = 24 * time.Hour
	readBackRetry       = time.Second
	// listReplyLimit bounds a list page's answer: the local API's bound on a call's answer, maxInvokeBytes.
	listReplyLimit = 1 << 20
	// maxReadBackPages bounds a read-back's pages, so a Function whose cursor never ends cannot hold the session reads.
	maxReadBackPages = 1024
)

// The CloudEvents the revocations Function receives (ADR-0377 Decision 6).
const (
	eventKeep = "funcd.oidc.revocation.keep"
	eventList = "funcd.oidc.revocation.list"
)

// Revocation is one record: one session, or every session of a subject signed in at or before Before.
type Revocation struct {
	SID       string    `json:"sid,omitempty"`
	Sub       string    `json:"sub,omitempty"`
	Before    time.Time `json:"before,omitzero"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// RevocationStore keeps a provider's records beyond the process: the revocations Function's driver.
type RevocationStore interface {
	Keep(ctx context.Context, ns v1.NamespaceName, provider v1.ObjectName, r Revocation) error
	List(ctx context.Context, ns v1.NamespaceName, provider v1.ObjectName, after string) ([]Revocation, string, error)
}

// FunctionCaller calls the Function fn of ns with a CloudEvent of eventType from source whose data is data, and returns
// its answer's body, at most limit bytes, none for 0: the hooks' invoker as the caller invoke.SignInRevocations, within
// the Function's spec.timeout (ADR-0341 Decision 2, ADR-0377 Decision 6).
type FunctionCaller interface {
	Call(ctx context.Context, ns v1.NamespaceName, fn v1.ObjectName, eventType, source string, data []byte, limit int64) ([]byte, error)
}

// functionStore is the RevocationStore over each provider's spec.revocationsFunction.
type functionStore struct {
	store  store.Store
	caller FunctionCaller
}

// function is the provider's spec.revocationsFunction.
func (f functionStore) function(ctx context.Context, ns v1.NamespaceName, provider v1.ObjectName) (v1.ObjectName, error) {
	const op = "oidc.functionStore"
	obj, err := f.store.Get(ctx, v1.KindOIDCProvider.GVK(), ns, provider)
	if err != nil {
		return "", fault.Wrapf(err, fault.KindOf(err), op, "get OIDCProvider %s/%s", ns, provider)
	}
	p, ok := obj.(*v1.OIDCProvider)
	if !ok || p.Spec.RevocationsFunction == "" {
		return "", fault.Unavailablef(op, "the OIDCProvider %s/%s names no revocations Function", ns, provider)
	}
	return p.Spec.RevocationsFunction, nil
}

func revocationSource(ns v1.NamespaceName, provider v1.ObjectName) string {
	return fmt.Sprintf("funcd://%s/oidcprovider/%s", ns, provider)
}

func (f functionStore) Keep(ctx context.Context, ns v1.NamespaceName, provider v1.ObjectName, r Revocation) error {
	fn, err := f.function(ctx, ns, provider)
	if err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return fault.Wrapf(err, fault.Internal, "oidc.functionStore.Keep", "encode the record")
	}
	_, err = f.caller.Call(ctx, ns, fn, eventKeep, revocationSource(ns, provider), data, 0)
	return err
}

func (f functionStore) List(ctx context.Context, ns v1.NamespaceName, provider v1.ObjectName, after string) ([]Revocation, string, error) {
	const op = "oidc.functionStore.List"
	fn, err := f.function(ctx, ns, provider)
	if err != nil {
		return nil, "", err
	}
	data, err := json.Marshal(struct {
		After string `json:"after"`
	}{after})
	if err != nil {
		return nil, "", fault.Wrapf(err, fault.Internal, op, "encode the cursor")
	}
	body, err := f.caller.Call(ctx, ns, fn, eventList, revocationSource(ns, provider), data, listReplyLimit)
	if err != nil {
		return nil, "", err
	}
	var page struct {
		Records []Revocation `json:"records"`
		Next    string       `json:"next"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, "", fault.Unavailablef(op, "the revocations Function %s/%s answered no page of records", ns, fn)
	}
	return page.Records, page.Next, nil
}

// errNoRevocationsCaller is a provider that names a revocations Function on a platform that calls none.
var errNoRevocationsCaller = errors.New("no caller of revocations Functions is configured")

// revocations is the edge's index of the sessions its providers signed out (ADR-0377 Decision 4): per provider, the
// revoked sids and each subject's cutoff, each until its expiry, and the Function whose records it merged.
type revocations struct {
	store RevocationStore // nil: a provider that names a Function is not usable
	group singleflight.Group

	mu        sync.Mutex
	providers map[providerKey]*providerRevocations
}

type providerRevocations struct {
	sids     map[string]time.Time // sid → expiresAt
	subs     map[string]cutoff
	readFrom v1.ObjectName // the Function whose records are merged, "" while none is
	failedAt time.Time     // the last failed read-back
	failure  error
}

// cutoff signs out every session of a subject whose ID token was issued at or before before, until expires.
type cutoff struct {
	before, expires time.Time
}

func newRevocations(s RevocationStore) *revocations {
	return &revocations{store: s, providers: map[providerKey]*providerRevocations{}}
}

// of is k's records, created empty; the caller holds mu.
func (x *revocations) of(k providerKey) *providerRevocations {
	p := x.providers[k]
	if p == nil {
		p = &providerRevocations{sids: map[string]time.Time{}, subs: map[string]cutoff{}}
		x.providers[k] = p
	}
	return p
}

// apply merges r into k's records: of two entries for one sid, or two cutoffs for one subject, the later wins, and
// nothing is dropped but the entries past their expiry at now (ADR-0377 Decisions 4 and 7).
func (x *revocations) apply(k providerKey, r Revocation, now time.Time) {
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.of(k)
	p.merge(r, now)
	p.drop(now)
}

func (p *providerRevocations) merge(r Revocation, now time.Time) {
	if !r.ExpiresAt.After(now) {
		return
	}
	switch {
	case r.SID != "":
		if r.ExpiresAt.After(p.sids[r.SID]) {
			p.sids[r.SID] = r.ExpiresAt
		}
	case r.Sub != "":
		c := p.subs[r.Sub]
		if r.Before.After(c.before) {
			c.before = r.Before
		}
		if r.ExpiresAt.After(c.expires) {
			c.expires = r.ExpiresAt
		}
		p.subs[r.Sub] = c
	}
}

// drop forgets the entries past their expiry at now.
func (p *providerRevocations) drop(now time.Time) {
	for sid, exp := range p.sids {
		if !exp.After(now) {
			delete(p.sids, sid)
		}
	}
	for sub, c := range p.subs {
		if !c.expires.After(now) {
			delete(p.subs, sub)
		}
	}
}

// revoked reports whether k signed out the session sid, or every session of sub whose ID token was issued at issued.
func (x *revocations) revoked(k providerKey, sid, sub string, issued, now time.Time) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.providers[k]
	if p == nil {
		return false
	}
	if exp, ok := p.sids[sid]; sid != "" && ok && exp.After(now) {
		return true
	}
	c, ok := p.subs[sub]
	return sub != "" && ok && c.expires.After(now) && !issued.After(c.before)
}

// ready merges fn's records into k's once after a start or a change of fn, before a session read uses them: one
// read-back at a time per provider serves every waiting read, and a failed one is tried again no sooner than
// readBackRetry after it (ADR-0377 Decision 7). fn "" keeps the records in memory only.
func (x *revocations) ready(ctx context.Context, k providerKey, fn v1.ObjectName, now func() time.Time) error {
	if fn == "" {
		return nil
	}
	x.mu.Lock()
	p := x.of(k)
	read, failedAt, failure := p.readFrom == fn, p.failedAt, p.failure
	x.mu.Unlock()
	switch {
	case read:
		return nil
	case x.store == nil:
		return errNoRevocationsCaller
	case failure != nil && now().Sub(failedAt) < readBackRetry:
		return failure
	}
	_, err, _ := x.group.Do(string(k.ns)+"/"+string(k.name)+"/"+string(fn), func() (interface{}, error) {
		return nil, x.readBack(context.WithoutCancel(ctx), k, fn, now)
	})
	return err
}

// readBack lists fn's records page by page and merges each into k's, keeping what a delivery applied meanwhile.
func (x *revocations) readBack(ctx context.Context, k providerKey, fn v1.ObjectName, now func() time.Time) error {
	x.mu.Lock()
	done := x.of(k).readFrom == fn
	x.mu.Unlock()
	if done {
		return nil
	}
	err := x.list(ctx, k, now)
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.of(k)
	if err != nil {
		p.failedAt, p.failure = now(), fmt.Errorf("the revocations Function %q could not be read back: %w", fn, err)
		return p.failure
	}
	p.readFrom, p.failure = fn, nil
	p.drop(now())
	return nil
}

func (x *revocations) list(ctx context.Context, k providerKey, now func() time.Time) error {
	after := ""
	for range maxReadBackPages {
		records, next, err := x.store.List(ctx, k.ns, k.name, after)
		if err != nil {
			return err
		}
		x.mu.Lock()
		p := x.of(k)
		for _, r := range records {
			p.merge(r, now())
		}
		x.mu.Unlock()
		if next == "" {
			return nil
		}
		if next == after {
			return fault.Unavailablef("oidc.revocations", "the list's next cursor %q repeats", next)
		}
		after = next
	}
	return fault.Unavailablef("oidc.revocations", "the list runs past %d pages", maxReadBackPages)
}
