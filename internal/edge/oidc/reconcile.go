package oidc

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/edge/router"
	"github.com/pyvvo/funcd/internal/ownedstore"
	"github.com/pyvvo/funcd/internal/platform/clock"
	"github.com/pyvvo/funcd/internal/platform/hold"
	"github.com/pyvvo/funcd/internal/route/owned"
	"github.com/pyvvo/funcd/internal/store"
)

const condReady = v1.ConditionType("Ready")

// The client's reasons (ADR-0336 Decision 7): ClientReady on Ready while a usable client exists, the others on Ready
// without one and on ClientSynced with one. ClientSynced is True, with no reason, once a pass applied the callbacks
// and rotate.
const (
	ReasonClientReady        = "ClientReady"
	ReasonSecretNotOwned     = "SecretNotOwned"
	ReasonUnused             = "Unused"
	ReasonRegistrationFailed = "RegistrationFailed"
	ReasonSecretIssueFailed  = "SecretIssueFailed"
	ReasonRotationRefused    = "RotationRefused"
)

// ReasonRevocationsFunctionNotFound holds a provider not Ready while its spec.revocationsFunction names no Function of
// its namespace, after ADR-0335 Decision 10's reasons and the client's (ADR-0377 Decision 6).
const ReasonRevocationsFunctionNotFound = "RevocationsFunctionNotFound"

// ReasonProviderNotReady holds an OIDCClient back, Pending, while its provider fails one of ADR-0335 Decision 10's checks
// other than ClientSecretMissing; the message names the check (ADR-0376 Decision 5).
const ReasonProviderNotReady = "ProviderNotReady"

// ReconcilerDeps configures the OIDCProvider reconciler (ADR-0336 Contracts). Client reaches a provider outside funcd
// (nil: ADR-0335 Decision 7's back channel); an add-on engine is reached at its own address. BaseDomain names the
// namespace hosts (ADR-0240), Addons the add-on objects (nil: none). EngineEdge is the base URL an add-on engine reaches
// the edge at, "" when none does (ADR-0377 Decision 5); nil is none.
type ReconcilerDeps struct {
	Store             store.Store
	CallbackURL       func(host string) string
	Client            *http.Client
	Held              hold.NamespaceGate
	SupervisionPeriod time.Duration
	BaseDomain        string
	Addons            Addons
	EngineEdge        func() string
	Logger            *slog.Logger
}

// Reconciler is the one reconciler of the OIDCProvider kind (ADR-0336 Decision 7) and of the OIDCClient kind (ADR-0376
// Decision 5): ADR-0335 Decision 10's checks, then the client's registration and upkeep, with one code for both.
type Reconciler struct {
	store    store.Store
	callback func(host string) string
	back     backChannel
	held     hold.NamespaceGate
	period   time.Duration
	base     string
	addons   Addons
	engine   func() string
	log      *slog.Logger
	clock    clock.Clock

	mu      sync.Mutex
	refused map[v1.ObjectRef]time.Time // the last rotation the provider refused, by the client's owner
}

// NewReconciler builds the reconciler.
func NewReconciler(d ReconcilerDeps) *Reconciler {
	r := &Reconciler{store: d.Store, callback: d.CallbackURL, back: newBackChannel(nil), held: d.Held, period: d.SupervisionPeriod,
		base: d.BaseDomain, addons: d.Addons, engine: d.EngineEdge, log: d.Logger, clock: clock.System(), refused: map[v1.ObjectRef]time.Time{}}
	if d.Client != nil {
		r.back.global = d.Client
	}
	if r.held == nil {
		r.held = hold.NeverNamespace
	}
	if r.period <= 0 {
		r.period = controller.SupervisionPeriod
	}
	if r.addons == nil {
		r.addons = noAddons{}
	}
	if r.engine == nil {
		r.engine = func() string { return "" }
	}
	if r.log == nil {
		r.log = slog.Default()
	}
	r.log = r.log.With("component", "edge.oidc.reconciler")
	if r.callback == nil {
		r.callback = func(host string) string { return "http://" + host + callbackPath }
	}
	return r
}

// BackChannelClient is the client of a provider's calls over rt, with ADR-0335 Decision 7's timeout and size cap; nil
// rt is Decision 7's transport.
func BackChannelClient(rt http.RoundTripper) *http.Client { return newBackChannel(rt).global }

// Reconcile runs one pass over an OIDCProvider or an OIDCClient, each runtime.supervisionPeriod and on every change of
// it, its Secrets or a watched object; it makes no call while the namespace is held (ADR-0290, ADR-0336 Decision 3).
func (r *Reconciler) Reconcile(ctx context.Context, req controller.Request) (controller.Result, error) {
	if r.held.HeldIn(req.Namespace) {
		return controller.Result{RequeueAfter: r.period}, nil
	}
	if req.GVK.Kind == v1.KindOIDCClient {
		return r.reconcileClient(ctx, req)
	}
	s, err := read(ctx, r.store, r.addons, req.Namespace, req.Name)
	if fault.KindOf(err) == fault.NotFound {
		return controller.Result{}, nil // the owner collector deletes the client Secret; the provider purges the client
	}
	if err != nil {
		return controller.Result{}, err
	}
	p := s.provider
	before, _ := json.Marshal(p.Status)
	if err := r.pass(ctx, s); err != nil {
		return controller.Result{}, err
	}
	p.Status.ObservedGeneration = p.Generation
	after, _ := json.Marshal(p.Status)
	return r.save(ctx, p, string(after) != string(before))
}

// reconcileClient runs one pass over an OIDCClient (ADR-0376 Decision 5).
func (r *Reconciler) reconcileClient(ctx context.Context, req controller.Request) (controller.Result, error) {
	const op = "oidc.reconcileClient"
	obj, err := r.store.Get(ctx, v1.KindOIDCClient.GVK(), req.Namespace, req.Name)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		return controller.Result{}, nil // the owner collector deletes its Secret; the provider purges the client
	case err != nil:
		return controller.Result{}, fault.Wrapf(err, fault.KindOf(err), op, "get OIDCClient %s/%s", req.Namespace, req.Name)
	}
	c, ok := obj.(*v1.OIDCClient)
	if !ok {
		return controller.Result{}, fault.Internalf(op, "object %s/%s is not an OIDCClient", req.Namespace, req.Name)
	}
	before, _ := json.Marshal(c.Status)
	if err := r.clientPass(ctx, c); err != nil {
		return controller.Result{}, err
	}
	c.Status.ObservedGeneration = c.Generation
	after, _ := json.Marshal(c.Status)
	return r.save(ctx, c, string(after) != string(before))
}

// save writes o when the pass changed its status, and runs the next pass after runtime.supervisionPeriod; a write that
// lost a race runs it at once.
func (r *Reconciler) save(ctx context.Context, o v1.Object, changed bool) (controller.Result, error) {
	if changed {
		if _, err := r.store.Update(ctx, o); err != nil {
			if fault.KindOf(err) == fault.Conflict {
				return controller.Result{Requeue: true}, nil
			}
			m := o.GetObjectMeta()
			return controller.Result{}, fault.Wrapf(err, fault.KindOf(err), "oidc.Reconcile", "update %s %s/%s status",
				o.GroupVersionKind().Kind, m.Namespace, m.Name)
		}
	}
	return controller.Result{RequeueAfter: r.period}, nil
}

// pass runs ADR-0335 Decision 10's checks in order, a failing one ending the pass with Ready=False, then the client.
func (r *Reconciler) pass(ctx context.Context, s *source) error {
	p := s.provider
	if p.Spec.SessionSecret == "" && s.session == nil {
		sec, err := r.createSessionSecret(ctx, p)
		if err != nil {
			notReady(p, ReasonSecretIssueFailed, fmt.Sprintf("the Secret %q that holds the provider's session key could not be created: %v", p.SessionSecretName(), err))
			return nil
		}
		s.session = sec
	}
	d, address, c, cerr := r.reach(ctx, s, "")
	if cerr != nil {
		notReady(p, cerr.reason, cerr.message)
		return nil
	}
	if p.Spec.Client.Registration == nil {
		id, _ := s.credentials()
		p.Status.ClientID = id
		ready(p)
		p.Status.Conditions = slices.DeleteFunc(p.Status.Conditions, func(c v1.Condition) bool { return c.Type == v1.ConditionClientSynced })
		return r.revocationsFunction(ctx, p)
	}
	if err := r.upkeep(ctx, providerRegistrant(p, s.client), d, address, c); err != nil {
		return err
	}
	return r.revocationsFunction(ctx, p)
}

// revocationsFunction sets Ready=False with RevocationsFunctionNotFound while spec.revocationsFunction names no Function
// of the provider's namespace, unless an earlier check already failed (ADR-0377 Decision 6).
func (r *Reconciler) revocationsFunction(ctx context.Context, p *v1.OIDCProvider) error {
	name := p.Spec.RevocationsFunction
	if c, ok := p.Status.Conditions.Get(condReady); name == "" || ok && c.Status == v1.ConditionFalse {
		return nil
	}
	_, err := r.store.Get(ctx, v1.KindFunction.GVK(), p.Namespace, name)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		notReady(p, ReasonRevocationsFunctionNotFound, fmt.Sprintf("spec.revocationsFunction %q names no Function of namespace %s", name, p.Namespace))
	case err != nil:
		return fault.Wrapf(err, fault.KindOf(err), "oidc.revocationsFunction", "get Function %s/%s", p.Namespace, name)
	}
	return nil
}

// clientPass runs ADR-0336 Decisions 2 to 4, 6 and 7 for an OIDCClient, after its provider's checks: a missing provider
// is ProviderNotFound, and one that fails a check of ADR-0335 Decision 10 other than ClientSecretMissing is
// ProviderNotReady; a provider Pending for want of its own client holds no client back (ADR-0376 Decision 5).
func (r *Reconciler) clientPass(ctx context.Context, c *v1.OIDCClient) error {
	s, err := read(ctx, r.store, r.addons, c.Namespace, c.Spec.Provider)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		notReady(c, router.ReasonProviderNotFound, fmt.Sprintf("spec.provider %q names no OIDCProvider of namespace %s", c.Spec.Provider, c.Namespace))
		return nil
	case err != nil:
		return err
	}
	d, address, hc, cerr := r.reach(ctx, s, c.Name)
	if cerr != nil {
		notReady(c, ReasonProviderNotReady, fmt.Sprintf("the OIDCProvider %q fails its check %s: %s", c.Spec.Provider, cerr.reason, cerr.message))
		return nil
	}
	sec, err := secret(ctx, r.store, c.Namespace, c.ClientSecretName())
	if err != nil {
		return err
	}
	return r.upkeep(ctx, clientRegistrant(c, s.provider, sec), d, address, hc)
}

// reach runs ADR-0335 Decision 10's checks for a sign-in with client, "" for the provider's own, and reads the
// provider's discovery: the document, the engine's own address and the client that reaches the provider.
func (r *Reconciler) reach(ctx context.Context, s *source, client v1.ObjectName) (discovery, string, *http.Client, *checkError) {
	if _, cerr := s.check(client); cerr != nil {
		return discovery{}, "", nil, cerr
	}
	address, cerr := s.address()
	if cerr != nil {
		return discovery{}, "", nil, cerr
	}
	c := r.back.client(address)
	d, cerr := discover(ctx, c, s.provider.Spec.Issuer, address)
	return d, address, c, cerr
}

// registrant is a client funcd registers and keeps at a provider (ADR-0336): an OIDCProvider's own, or an OIDCClient,
// which the same code keeps (ADR-0376 Decision 5). owner owns the client's Secret and holds the status the code writes;
// the other fields are what the pass read at its start.
type registrant struct {
	owner       v1.StatusObject
	stance      stanceKey
	secretName  v1.ObjectName
	secret      *v1.Secret // nil when missing
	clientName  string     // the client_name it registers
	tokenSecret v1.ObjectName
	rotate      int64
	clientID    *string
	callbacks   *[]string
	observed    *int64
}

// stanceKey is what a host's stance names to sign in with a registrant's client: the provider and the client, "" for
// the provider's own (ADR-0376 Decision 3).
type stanceKey struct {
	provider v1.ObjectName
	client   v1.ObjectName
}

// providerRegistrant is the own client of p, which client.registration has funcd register.
func providerRegistrant(p *v1.OIDCProvider, sec *v1.Secret) registrant {
	reg := p.Spec.Client.Registration
	return registrant{owner: p, stance: stanceKey{provider: p.Name}, secretName: p.ClientSecretName(), secret: sec,
		clientName: fmt.Sprintf("funcd %s %s", p.Namespace, p.Name), tokenSecret: reg.TokenSecret, rotate: reg.Rotate,
		clientID: &p.Status.ClientID, callbacks: &p.Status.Callbacks, observed: &p.Status.ObservedRotate}
}

// clientRegistrant is the client c, registered at p with the provider's tokenSecret when it sets one; its client_name is
// its displayName, else funcd <ns> <name> (ADR-0376 Decision 5).
func clientRegistrant(c *v1.OIDCClient, p *v1.OIDCProvider, sec *v1.Secret) registrant {
	g := registrant{owner: c, stance: stanceKey{provider: c.Spec.Provider, client: c.Name}, secretName: c.ClientSecretName(),
		secret: sec, clientName: cmp.Or(c.Spec.DisplayName, fmt.Sprintf("funcd %s %s", c.Namespace, c.Name)), rotate: c.Spec.Rotate,
		clientID: &c.Status.ClientID, callbacks: &c.Status.Callbacks, observed: &c.Status.ObservedRotate}
	if reg := p.Spec.Client.Registration; reg != nil {
		g.tokenSecret = reg.TokenSecret
	}
	return g
}

func (g registrant) ref() v1.ObjectRef {
	m := g.owner.GetObjectMeta()
	return v1.ObjectRef{Kind: g.owner.GroupVersionKind().Kind, Namespace: m.Namespace, Name: m.Name}
}

// noun is what a message calls the owner.
func (g registrant) noun() string {
	if g.stance.client != "" {
		return "client"
	}
	return "provider"
}

func (g registrant) notOwned() string {
	return fmt.Sprintf("the Secret %q exists and funcd did not write it for this %s; it is left alone", g.secretName, g.noun())
}

// upkeepPass is one pass's inputs: the callbacks and rotate it read at its start (ADR-0336 Decision 3), and where the
// client's logout tokens go, "" for nowhere (ADR-0377 Decision 5).
type upkeepPass struct {
	g         registrant
	d         discovery
	address   string
	client    *http.Client
	callbacks []string
	rotate    int64
	logout    string
}

// logoutURI is where a client's logout tokens go (ADR-0377 Decision 5): with discovery's backchannel_logout_supported,
// the edge an add-on engine reaches, which is none where its engine reaches nothing, else the first callback's origin.
func (r *Reconciler) logoutURI(d discovery, address string, callbacks []string) string {
	if !d.BackchannelLogoutSupported || len(callbacks) == 0 {
		return ""
	}
	if address != "" {
		base := r.engine()
		if base == "" {
			return ""
		}
		return strings.TrimSuffix(base, "/") + backchannelLogoutPath
	}
	return strings.TrimSuffix(callbacks[0], callbackPath) + backchannelLogoutPath
}

// upkeep registers or keeps g's client (ADR-0336 Decisions 2, 3 and 7).
func (r *Reconciler) upkeep(ctx context.Context, g registrant, d discovery, address string, c *http.Client) error {
	callbacks, err := r.callbacks(ctx, g.ref().Namespace, g.stance)
	if err != nil {
		return err
	}
	u := upkeepPass{g: g, d: d, address: address, client: c, callbacks: callbacks, rotate: g.rotate,
		logout: r.logoutURI(d, address, callbacks)}
	if g.secret != nil && !ownedstore.Marked(g.secret.OwnerReferences, g.owner) {
		notReady(g.owner, ReasonSecretNotOwned, g.notOwned())
		return nil
	}
	cur := storedOf(g.secret)
	if len(callbacks) == 0 {
		msg := "no host signs callers in with this " + g.noun()
		if cur != nil {
			*g.clientID = cur.id
			ready(g.owner)
			upkept(g.owner, ReasonUnused, msg+"; the client is kept")
		} else {
			notReady(g.owner, ReasonUnused, msg+"; nothing is registered")
			upkept(g.owner, ReasonUnused, msg)
		}
		return nil
	}
	if cur == nil {
		return r.registerNew(ctx, u, "")
	}
	uri, err := rebase(cur.uri, address)
	if err != nil {
		return r.registerNew(ctx, u, "the stored registration_client_uri is not a URL")
	}
	info, status, err := register(ctx, c, http.MethodGet, uri, cur.token, nil)
	switch {
	case gone(status):
		return r.registerNew(ctx, u, fmt.Sprintf("the provider no longer knows the client (%d)", status))
	case err != nil:
		ready(g.owner)
		upkept(g.owner, ReasonRegistrationFailed, "the client could not be read: "+err.Error())
		return nil
	}
	token := cmpOr(info.RegistrationToken, cur.token)
	stale := !masked(info.ClientSecret) && info.ClientSecret != cur.secret
	drift := !slices.Equal(callbacks, *g.callbacks) || !sameSet(callbacks, info.RedirectURIs)
	// A read that leaves out client_name triggers nothing (ADR-0376 Decision 5).
	renamed := info.ClientName != "" && info.ClientName != g.clientName
	pending := u.rotate > *g.observed
	// A refused rotation goes again once each supervision period, no faster.
	rotation := pending && !r.refusedRecently(g)
	// A client registered before funcd sent where a sign-out returns gets it once: a read that names none (#1628).
	unreturning := d.EndSessionEndpoint != "" && len(callbacks) == 1 && info.PostLogoutRedirectURI == "" &&
		len(info.PostLogoutRedirectURIs) == 0
	// A read whose logout URI is not the wanted one gets it: a new port after a start, a removed host (ADR-0377 Decision 5).
	relogout := info.BackchannelLogoutURI != u.logout
	if !stale && !drift && !renamed && !rotation && !unreturning && !relogout {
		if token != cur.token {
			next := *cur
			next.token = token
			if err := r.write(ctx, g, next); err != nil {
				return r.issueFailed(g, true, err)
			}
		}
		*g.clientID = cur.id
		ready(g.owner)
		if !pending {
			upkept(g.owner, "", "")
		}
		return nil
	}
	return r.update(ctx, u, *cur, uri, token)
}

// update sends RFC 7592's PUT and stores its answer, then records the callbacks and rotate the pass read; a rotation
// whose answer keeps the stored secret is RotationRefused, and a gone client is registered again.
func (r *Reconciler) update(ctx context.Context, u upkeepPass, cur stored, uri, token string) error {
	g := u.g
	body := metadata(g.clientName, u.callbacks, u.d.authMethod(), u.logout)
	body.ClientID = cur.id
	info, status, err := register(ctx, u.client, http.MethodPut, uri, token, &body)
	switch {
	case gone(status):
		return r.registerNew(ctx, u, fmt.Sprintf("the provider no longer knows the client (%d)", status))
	case err != nil:
		ready(g.owner)
		upkept(g.owner, ReasonRegistrationFailed, "the client could not be updated: "+err.Error())
		return nil
	}
	answered := info.ClientSecret
	if masked(answered) {
		answered = ""
	}
	next := stored{id: cmpOr(info.ClientID, cur.id), secret: cmpOr(answered, cur.secret),
		token: cmpOr(info.RegistrationToken, token), uri: cmpOr(info.RegistrationURI, cur.uri)}
	refused := u.rotate > *g.observed && next.secret == cur.secret
	if next != cur {
		if err := r.write(ctx, g, next); err != nil {
			return r.issueFailed(g, true, err)
		}
	}
	*g.callbacks, *g.clientID = u.callbacks, next.id
	ready(g.owner)
	if refused {
		r.mu.Lock()
		r.refused[g.ref()] = r.clock.Now()
		r.mu.Unlock()
		upkept(g.owner, ReasonRotationRefused, fmt.Sprintf("the provider kept the client's secret on the update; rotate %d is sent again each %s", u.rotate, r.period))
		return nil
	}
	*g.observed = u.rotate
	upkept(g.owner, "", "")
	return nil
}

// registerNew registers the client (RFC 7591 POST), stores the answer and records what the pass read.
func (r *Reconciler) registerNew(ctx context.Context, u upkeepPass, why string) error {
	g := u.g
	ref := g.ref()
	if why != "" {
		r.log.InfoContext(ctx, "registering the client again", "namespace", ref.Namespace, "kind", ref.Kind, "name", ref.Name, "why", why)
	}
	fail := func(msg string) error {
		notReady(g.owner, ReasonRegistrationFailed, msg)
		upkept(g.owner, ReasonRegistrationFailed, msg)
		return nil
	}
	if u.d.RegistrationEndpoint == "" {
		return fail("the discovery document names no registration_endpoint")
	}
	token := ""
	if name := g.tokenSecret; name != "" {
		sec, err := secret(ctx, r.store, ref.Namespace, name)
		if err != nil {
			return err
		}
		if sec == nil || len(sec.Spec.Data[keyTokenSecret]) == 0 {
			return fail(fmt.Sprintf("the Secret %q of the provider's spec.client.registration.tokenSecret holds no %s", name, keyTokenSecret))
		}
		token = string(sec.Spec.Data[keyTokenSecret])
	}
	endpoint, err := rebase(u.d.RegistrationEndpoint, u.address)
	if err != nil {
		return fail(err.Error())
	}
	body := metadata(g.clientName, u.callbacks, u.d.authMethod(), u.logout)
	info, _, err := register(ctx, u.client, http.MethodPost, endpoint, token, &body)
	if err != nil {
		return fail("the client could not be registered: " + err.Error())
	}
	next := stored{id: info.ClientID, secret: info.ClientSecret, token: info.RegistrationToken, uri: info.RegistrationURI}
	if next.id == "" || next.secret == "" || next.uri == "" {
		return fail("the registration's answer holds no client_id, client_secret or registration_client_uri")
	}
	if err := r.write(ctx, g, next); err != nil {
		return r.issueFailed(g, false, err)
	}
	*g.callbacks, *g.observed, *g.clientID = u.callbacks, u.rotate, next.id
	ready(g.owner)
	upkept(g.owner, "", "")
	return nil
}

// issueFailed reports a failed Secret write: on ClientSynced while a usable client exists, else on Ready. A Secret
// another wrote since the pass began is SecretNotOwned.
func (r *Reconciler) issueFailed(g registrant, usable bool, err error) error {
	reason, msg := ReasonSecretIssueFailed, "the client could not be written to its Secret: "+err.Error()
	if errors.Is(err, ownedstore.ErrNotOwned) {
		reason, msg = ReasonSecretNotOwned, g.notOwned()
	}
	if usable && reason == ReasonSecretIssueFailed {
		ready(g.owner)
		upkept(g.owner, reason, msg)
		return nil
	}
	notReady(g.owner, reason, msg)
	upkept(g.owner, reason, msg)
	return nil
}

// createSessionSecret creates the Secret of a provider with no spec.sessionSecret: 32 bytes from crypto/rand under
// SESSION_KEY, with the provider's marker and controller reference. It runs only after a read found no Secret of that
// name, and a Secret that appeared meanwhile fails the create rather than being written over (ADR-0375 Decision 11).
func (r *Reconciler) createSessionSecret(ctx context.Context, p *v1.OIDCProvider) (*v1.Secret, error) {
	key := make([]byte, sessionKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	obj, _ := v1.NewObject(v1.KindSecret)
	sec, _ := obj.(*v1.Secret)
	sec.Namespace, sec.Name, sec.ResourceGroup = p.Namespace, p.SessionSecretName(), p.ResourceGroup
	sec.OwnerReferences = ownedstore.Refs(p, v1.DeletionDelete)
	sec.Spec = v1.SecretSpec{Type: v1.SecretTypeOpaque, Data: map[string][]byte{keySessionKey: key}}
	created, err := r.store.Create(ctx, sec)
	if err != nil {
		return nil, err
	}
	out, ok := created.(*v1.Secret)
	if !ok {
		return nil, fault.Internalf("oidc.createSessionSecret", "object %s/%s is not a Secret", sec.Namespace, sec.Name)
	}
	return out, nil
}

// write writes the client into g's Secret, owned by its owner as an Identity owns its credential (ADR-0135, ADR-0336
// Decision 2): a Secret of that name funcd did not write is ownedstore.ErrNotOwned.
func (r *Reconciler) write(ctx context.Context, g registrant, c stored) error {
	obj, _ := v1.NewObject(v1.KindSecret)
	sec, _ := obj.(*v1.Secret)
	m := g.owner.GetObjectMeta()
	sec.Namespace, sec.Name, sec.ResourceGroup = m.Namespace, g.secretName, m.ResourceGroup
	sec.Spec = v1.SecretSpec{Type: v1.SecretTypeOpaque, Data: map[string][]byte{keyClientID: []byte(c.id),
		keyClientSecret: []byte(c.secret), keyRegistrationToken: []byte(c.token), keyRegistrationURI: []byte(c.uri)}}
	_, err := ownedstore.Ensure(ctx, r.store, g.owner, sec, v1.DeletionDelete)
	return err
}

func (r *Reconciler) refusedRecently(g registrant) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	at, ok := r.refused[g.ref()]
	return ok && r.clock.Now().Sub(at) < r.period
}

// callbacks are the sorted callbacks of every host whose effective stance names want (ADR-0336 Decision 2): a rule's,
// else its Route's, else the Namespace's edgeDefaults.auth; a Function served by name has its ingress.auth, else the
// Namespace's, on the namespace host; an add-on object has its own ingress.auth only (ADR-0332 Decision 5). A stance
// names its client with its provider, so the provider's own client keeps only the hosts that name no client (ADR-0376
// Decision 5).
func (r *Reconciler) callbacks(ctx context.Context, ns v1.NamespaceName, want stanceKey) ([]string, error) {
	const op = "oidc.callbacks"
	nsSpec, err := namespaceSpec(ctx, r.store, ns)
	if err != nil {
		return nil, err
	}
	var nsAuth *v1.RouteAuth
	if d := nsSpec.EdgeDefaults; d != nil {
		nsAuth = d.Auth.RouteAuth()
	}
	nsHost := router.NamespaceHost(ns, r.base)
	hosts := map[string]bool{}
	names := func(a *v1.RouteAuth) bool {
		provider, _, ok := a.OIDC()
		return ok && provider == want.provider && a.Client == want.client
	}
	routes, err := r.store.List(ctx, v1.KindRoute.GVK(), store.ListOptions{Namespace: ns})
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "list the Routes of %s", ns)
	}
	mode := nsSpec.DefaultExposure.Normalized()
	for _, o := range routes.Items {
		rt, ok := o.(*v1.Route)
		if !ok || router.RouteDisabled(rt.Spec.Enabled, owned.IsOwned(rt), mode) {
			continue
		}
		for i := range rt.Spec.Rules {
			if names(cmpAuth(rt.Spec.Rules[i].Auth, rt.Spec.Auth, nsAuth)) {
				hosts[canonicalHost(cmpOr(rt.Spec.Host, nsHost))] = true
			}
		}
	}
	fns, err := r.store.List(ctx, v1.KindFunction.GVK(), store.ListOptions{Namespace: ns})
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "list the Functions of %s", ns)
	}
	for _, o := range fns.Items {
		fn, ok := o.(*v1.Function)
		if !ok || !fn.Spec.Ingress.EnabledIn(nsSpec.DefaultExposure) {
			continue
		}
		if ing := fn.Spec.Ingress; ing != nil && (ing.Host != "" || ing.Path != "") {
			continue // its own Route, listed above
		}
		if names(cmpAuth(fn.Spec.Ingress.Stance(), nsAuth)) {
			hosts[canonicalHost(nsHost)] = true
		}
	}
	addons, err := r.addons.List(ctx, ns)
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "list the add-on objects of %s", ns)
	}
	for _, a := range addons {
		// An add-on object's entry is off only with ingress.enabled false (ADR-0332 Decision 5).
		if a.Ingress != nil && (a.Ingress.Enabled == nil || *a.Ingress.Enabled) && names(a.Ingress.Stance()) {
			hosts[canonicalHost(cmpOr(a.Ingress.Host, nsHost))] = true
		}
	}
	out := []string{}
	for h := range hosts {
		if h != "" {
			out = append(out, r.callback(h))
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// namespaceSpec is ns's spec; an absent Namespace is the zero spec.
func namespaceSpec(ctx context.Context, st store.Store, ns v1.NamespaceName) (v1.NamespaceSpec, error) {
	obj, err := st.Get(ctx, v1.KindNamespace.GVK(), "", v1.ObjectName(ns))
	switch {
	case fault.KindOf(err) == fault.NotFound:
		return v1.NamespaceSpec{}, nil
	case err != nil:
		return v1.NamespaceSpec{}, fault.Wrapf(err, fault.KindOf(err), "oidc.namespaceSpec", "get Namespace %s", ns)
	}
	n, _ := obj.(*v1.Namespace)
	if n == nil {
		return v1.NamespaceSpec{}, nil
	}
	return n.Spec, nil
}

// cmpAuth is the first stance set.
func cmpAuth(stances ...*v1.RouteAuth) *v1.RouteAuth {
	for _, a := range stances {
		if a != nil && a.Mode != "" {
			return a
		}
	}
	return nil
}

func cmpOr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func ready(o v1.StatusObject) {
	st := o.GetStatus()
	st.Phase = v1.PhaseReady
	st.Conditions.Set(v1.Condition{Type: condReady, Status: v1.ConditionTrue, Reason: ReasonClientReady, ObservedGeneration: o.GetObjectMeta().Generation})
}

func notReady(o v1.StatusObject, reason, message string) {
	st := o.GetStatus()
	st.Phase = v1.PhasePending
	st.Conditions.Set(v1.Condition{Type: condReady, Status: v1.ConditionFalse, Reason: reason, Message: message,
		ObservedGeneration: o.GetObjectMeta().Generation})
}

// upkept sets ClientSynced: True, with no reason, when reason is "", else False with reason.
func upkept(o v1.StatusObject, reason, message string) {
	c := v1.Condition{Type: v1.ConditionClientSynced, Status: v1.ConditionTrue, ObservedGeneration: o.GetObjectMeta().Generation}
	if reason != "" {
		c.Status, c.Reason, c.Message = v1.ConditionFalse, reason, message
	}
	o.GetStatus().Conditions.Set(c)
}
