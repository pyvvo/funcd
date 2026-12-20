package oidc

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/edge/router"
	"github.com/pyvvo/funcd/internal/testkit/oidcprovider"
)

// The ADR-0377 scenarios: back-channel logout ends the edge's sessions.

const (
	revocationsFn = v1.ObjectName("signin-revocations")
	tasks         = v1.ObjectName("tasks")
	tasksHost     = "tasks.example.com"
	otherHost     = "b.example.com"
)

// fakeRevocations is a revocations Function that keeps its records as a KV store would, and answers its list one record
// a page, so a read-back pages.
type fakeRevocations struct {
	mu       sync.Mutex
	records  map[string]Revocation
	failKeep bool
	failList bool
	keeps    int
	lists    int
	calls    []string // "<fn> <source> <type>"
	onList   func()   // runs during a list call, before it answers
}

func newFakeRevocations() *fakeRevocations {
	return &fakeRevocations{records: map[string]Revocation{}}
}

func (f *fakeRevocations) Call(_ context.Context, _ v1.NamespaceName, fn v1.ObjectName, eventType, source string, data []byte, _ int64) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, string(fn)+" "+source+" "+eventType)
	switch eventType {
	case eventKeep:
		f.keeps++
		defer f.mu.Unlock()
		if f.failKeep {
			return nil, fault.Unavailablef("test", "the revocations Function is down")
		}
		var r Revocation
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, fault.Invalidf("test", "not a record")
		}
		key := "sid:" + r.SID
		if r.SID == "" {
			key = "sub:" + r.Sub
		}
		f.records[key] = r
		return nil, nil
	case eventList:
		f.lists++
		if f.failList {
			f.mu.Unlock()
			return nil, fault.Unavailablef("test", "the revocations Function is down")
		}
		var req struct {
			After string `json:"after"`
		}
		_ = json.Unmarshal(data, &req)
		var keys []string
		for k := range f.records {
			if k > req.After {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		page := struct {
			Records []Revocation `json:"records"`
			Next    string       `json:"next"`
		}{Records: []Revocation{}}
		if len(keys) > 0 {
			page.Records = append(page.Records, f.records[keys[0]])
			if len(keys) > 1 {
				page.Next = keys[0]
			}
		}
		onList := f.onList
		f.mu.Unlock()
		if onList != nil {
			onList()
		}
		return json.Marshal(page)
	}
	f.mu.Unlock()
	return nil, fault.Invalidf("test", "unknown event %s", eventType)
}

func (f *fakeRevocations) counts() (keeps, lists int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.keeps, f.lists
}

func (f *fakeRevocations) set(mutate func(*fakeRevocations)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mutate(f)
}

// restart builds a new gate on the harness's store, as funcd's start does: its index is empty. caller is the platform's
// caller of revocations Functions, nil for none.
func (h *harness) restart(caller FunctionCaller) {
	h.t.Helper()
	var revocations FunctionCaller
	if caller != nil {
		revocations = caller
	}
	h.gate = New(Deps{Store: h.st, CallbackURL: func(host string) string { return "https://" + host + callbackPath }, HTTPS: h.https,
		BackChannel: h.idp.Transport(), Addons: h.addons, Revocations: revocations, Logger: slog.New(slog.DiscardHandler)})
	h.gate.clock = h.clock
}

// bclHarness is the scenarios' harness with sso's client made by hand on app.example.com and b.example.com, the provider
// sending logout tokens, and sso naming fn as its revocations Function unless fn is "".
func bclHarness(t *testing.T, fn v1.ObjectName, caller FunctionCaller) *harness {
	t.Helper()
	h := newHarness(t, harnessOptions{idp: oidcprovider.Options{BackchannelLogout: true}})
	h.withClient(func(p *v1.OIDCProvider) { p.Spec.RevocationsFunction = fn })
	h.restart(caller)
	return h
}

// deliver posts token to the edge's back-channel logout endpoint on host, as the provider does, with no cookie.
func (h *harness) deliver(host, token string) int {
	h.t.Helper()
	form := url.Values{"logout_token": {token}}
	req, err := http.NewRequestWithContext(h.ctx, http.MethodPost, h.appURL(host, backchannelLogoutPath), strings.NewReader(form.Encode()))
	require.NoError(h.t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Transport: h.browser.Transport, Timeout: 10 * time.Second}).Do(req)
	require.NoError(h.t, err)
	_ = resp.Body.Close()
	require.Equal(h.t, "no-store", resp.Header.Get("Cache-Control"))
	return resp.StatusCode
}

// navigates is the status of a navigation on host with the browser's cookies: 200 signed in, 302 sent to the provider.
func (h *harness) navigates(host string) int {
	h.t.Helper()
	resp, _ := h.get(http.MethodGet, h.appURL(host, "/"), navigate())
	return resp.StatusCode
}

// signedInOn signs the browser in on each host, in one session at the provider.
func (h *harness) signedInOn(hosts ...string) {
	h.t.Helper()
	for _, host := range hosts {
		require.Equal(h.t, "/", h.signIn(host, "/").Header.Get("Location"))
		require.Equal(h.t, http.StatusOK, h.navigates(host), "signed in on %s", host)
	}
}

func (h *harness) logoutToken(client string, mutate func(*oidcprovider.LogoutClaims)) string {
	h.t.Helper()
	c := h.idp.LogoutClaims(client)
	if mutate != nil {
		mutate(&c)
	}
	return h.idp.LogoutToken(oidcprovider.RS256, c)
}

func tasksApp() *v1.App {
	a := notesApp()
	a.Name = tasks
	a.Spec.OIDCClients = []v1.AppOIDCClient{{Name: tasks, OIDCClientSpec: v1.OIDCClientSpec{Provider: sso, DisplayName: "Tasks"}}}
	a.Spec.Routes = []v1.AppRoute{{Name: tasks, RouteSpec: v1.RouteSpec{Host: tasksHost, Auth: clientStance(sso, tasks),
		Rules: []v1.RouteRule{{Path: "/", Backend: v1.RouteBackend{Function: "app"}}}}}}
	return a
}

// scenario: bcl-other-app-signed-out
func TestScenarioBclOtherAppSignedOut(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{idp: oidcprovider.Options{BackchannelLogout: true}})
	h.withRegistration(true, nil)
	h.deploy(notesApp())
	for _, p := range tasksApp().Parts() {
		h.seed(p)
	}
	h.setStance(tasksHost, router.OIDCAuth{Provider: sso, Client: tasks})
	h.clientReady(notes)
	tasksClient := h.clientReady(tasks)
	h.signedInOn(notesHost, tasksHost)

	h.logoutOn(notesHost)
	require.Equal(t, http.StatusFound, h.navigates(notesHost), "the App's own sign-out ends its session")
	require.Equal(t, http.StatusOK, h.navigates(tasksHost), "the other App's session is still alive before the token")

	require.Equal(t, http.StatusOK, h.deliver(tasksHost, h.logoutToken(tasksClient.Status.ClientID, nil)))
	require.Equal(t, http.StatusFound, h.navigates(tasksHost), "the provider's logout token ends the other App's session")
}

// scenario: bcl-provider-logout
func TestScenarioBclProviderLogout(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, "", nil)
	h.signedInOn(appHost, otherHost)

	require.Equal(t, http.StatusOK, h.deliver(otherHost, h.logoutToken(appClient, nil)))
	require.Equal(t, http.StatusFound, h.navigates(appHost))
	require.Equal(t, http.StatusFound, h.navigates(otherHost), "every host of the provider's session is signed out")

	h.idp.NewSession()
	h.signedInOn(appHost) // a new session at the provider signs in again
}

// scenario: bcl-subject-logout
func TestScenarioBclSubjectLogout(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, "", nil)
	now := time.Now()
	h.idp.EditIDTokens(func(c *oidcprovider.Claims) { c.IssuedAt = now.Add(-time.Minute).Unix() })
	h.signedInOn(appHost)

	require.Equal(t, http.StatusOK, h.deliver(appHost, h.logoutToken(appClient, func(c *oidcprovider.LogoutClaims) {
		c.SessionID, c.IssuedAt = "", now.Add(-30*time.Second).Unix()
	})))
	require.Equal(t, http.StatusFound, h.navigates(appHost), "a session issued before the cutoff is signed out")

	h.idp.EditIDTokens(nil)
	h.signedInOn(appHost) // issued after the cutoff
}

// oracle: docs/design/oidc/backchannel-logout.fizz#NoAcknowledgedRevocationServed
// scenario: bcl-kept-across-restart
func TestScenarioBclKeptAcrossRestart(t *testing.T) {
	t.Parallel()
	fake := newFakeRevocations()
	fake.records["sid:earlier"] = Revocation{SID: "earlier", ExpiresAt: time.Now().Add(time.Hour)}
	h := bclHarness(t, revocationsFn, fake)
	h.signedInOn(appHost)

	require.Equal(t, http.StatusOK, h.deliver(appHost, h.logoutToken(appClient, nil)))
	fake.mu.Lock()
	kept := fake.records["sid:"+h.idp.SessionID()]
	calls := slices.Clone(fake.calls)
	fake.mu.Unlock()
	require.WithinDuration(t, h.clock.Now().Add(revocationRetention), kept.ExpiresAt, time.Second, "kept for the retention")
	require.Contains(t, calls, "signin-revocations funcd://staging/oidcprovider/sso "+eventKeep)

	_, before := fake.counts()
	h.restart(fake)
	require.Equal(t, http.StatusFound, h.navigates(appHost), "the read-back brings the revocation back")
	_, lists := fake.counts()
	require.Equal(t, before+2, lists, "two records, one a page")
	require.Equal(t, http.StatusFound, h.navigates(appHost))
	_, again := fake.counts()
	require.Equal(t, lists, again, "the records are read back once")
}

// oracle: docs/design/oidc/backchannel-logout.fizz#ALogoutTakesEffect
// scenario: bcl-keep-fails
func TestScenarioBclKeepFails(t *testing.T) {
	t.Parallel()
	fake := newFakeRevocations()
	h := bclHarness(t, revocationsFn, fake)
	h.signedInOn(appHost)

	fake.set(func(f *fakeRevocations) { f.failKeep = true })
	require.Equal(t, http.StatusServiceUnavailable, h.deliver(appHost, h.logoutToken(appClient, nil)))
	require.Equal(t, http.StatusFound, h.navigates(appHost), "the revocation holds at once")

	fake.set(func(f *fakeRevocations) { f.failKeep = false })
	require.Equal(t, http.StatusOK, h.deliver(appHost, h.logoutToken(appClient, nil)), "the provider's next delivery is kept")
	h.restart(fake)
	require.Equal(t, http.StatusFound, h.navigates(appHost), "kept across a restart")
}

// scenario: bcl-read-back-fails
func TestScenarioBclReadBackFails(t *testing.T) {
	t.Parallel()
	fake := newFakeRevocations()
	h := bclHarness(t, revocationsFn, fake)
	h.signedInOn(appHost)

	fake.set(func(f *fakeRevocations) { f.failList = true })
	_, before := fake.counts()
	h.restart(fake)
	require.Equal(t, http.StatusServiceUnavailable, h.navigates(appHost), "no session read before the read-back")
	require.Equal(t, http.StatusServiceUnavailable, h.navigates(appHost))
	_, lists := fake.counts()
	require.Equal(t, before+1, lists, "a failed read-back is not tried again within readBackRetry")

	fake.set(func(f *fakeRevocations) { f.failList = false })
	h.clock.Advance(readBackRetry)
	require.Equal(t, http.StatusOK, h.navigates(appHost), "served once the Function answers")
}

// scenario: bcl-memory-only
func TestScenarioBclMemoryOnly(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, "", nil)
	h.signedInOn(appHost)

	require.Equal(t, http.StatusOK, h.deliver(appHost, h.logoutToken(appClient, nil)))
	require.Equal(t, http.StatusFound, h.navigates(appHost))
	h.restart(nil)
	require.Equal(t, http.StatusOK, h.navigates(appHost), "a restart forgets a revocation no Function keeps")
}

// scenario: bcl-token-refused
func TestScenarioBclTokenRefused(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, "", nil)
	h.signedInOn(appHost)
	claims := func(mutate func(*oidcprovider.LogoutClaims)) string { return h.logoutToken(appClient, mutate) }
	cases := map[string]string{
		"foreign key":     h.idp.LogoutTokenWithForeignKey(h.idp.LogoutClaims(appClient)),
		"other issuer":    claims(func(c *oidcprovider.LogoutClaims) { c.Issuer = "https://other.example.com" }),
		"other audience":  claims(func(c *oidcprovider.LogoutClaims) { c.Audience = []string{"someone-else"} }),
		"no event":        claims(func(c *oidcprovider.LogoutClaims) { c.Events = nil }),
		"a nonce":         claims(func(c *oidcprovider.LogoutClaims) { c.Nonce = "n" }),
		"no sid or sub":   claims(func(c *oidcprovider.LogoutClaims) { c.SessionID, c.Subject = "", "" }),
		"old iat":         claims(func(c *oidcprovider.LogoutClaims) { c.IssuedAt = time.Now().Add(-3 * time.Minute).Unix() }),
		"future iat":      claims(func(c *oidcprovider.LogoutClaims) { c.IssuedAt = time.Now().Add(3 * time.Minute).Unix() }),
		"no iat":          claims(func(c *oidcprovider.LogoutClaims) { c.IssuedAt = 0 }),
		"no jti":          claims(func(c *oidcprovider.LogoutClaims) { c.JTI = "" }),
		"expired":         claims(func(c *oidcprovider.LogoutClaims) { c.Expiry = time.Now().Add(-time.Second).Unix() }),
		"not a JWT":       "not-a-token",
		"no logout_token": "",
		"an ID token":     h.idp.Token(oidcprovider.RS256, h.idp.Claims(appClient, "")),
	}
	for name, token := range cases {
		require.Equal(t, http.StatusBadRequest, h.deliver(appHost, token), name)
		require.Equal(t, http.StatusOK, h.navigates(appHost), "%s revokes nothing", name)
	}
	resp, _ := h.get(http.MethodGet, h.appURL(appHost, backchannelLogoutPath+"?logout_token="+claims(nil)), nil)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "a GET carries no form body")
	require.Equal(t, http.StatusOK, h.navigates(appHost))
}

// scenario: bcl-engine-pinned
func TestScenarioBclEnginePinned(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, "", nil)
	h.signedInOn(appHost)
	pinned := func(ns v1.NamespaceName) int {
		form := url.Values{"logout_token": {h.logoutToken(appClient, nil)}}
		req := httptest.NewRequestWithContext(WithCallerNamespace(h.ctx, ns), http.MethodPost, "http://10.63.0.1:8080"+backchannelLogoutPath,
			strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.gate.Auth(rec, req)
		return rec.Code
	}
	require.Equal(t, http.StatusForbidden, pinned("other"), "an engine of another namespace")
	require.Equal(t, http.StatusOK, h.navigates(appHost), "nothing is revoked")
	require.Equal(t, http.StatusOK, pinned(staging), "an engine of the provider's namespace")
	require.Equal(t, http.StatusFound, h.navigates(appHost))
}

// scenario: bcl-registration
func TestScenarioBclRegistration(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{idp: oidcprovider.Options{BackchannelLogout: true}})
	h.withRegistration(false, nil)
	p, _ := h.registered()
	client := h.idp.Clients()[p.Status.ClientID]
	require.Equal(t, "https://"+appHost+backchannelLogoutPath, client.BackchannelLogoutURI)
	require.True(t, client.BackchannelLogoutSessionRequired)

	older := h.idp.Snapshot()
	c := older[p.Status.ClientID]
	c.BackchannelLogoutURI, c.BackchannelLogoutSessionRequired = "", false
	older[p.Status.ClientID] = c
	h.idp.Restore(older)
	updates := h.idp.Calls(oidcprovider.OpUpdate)
	h.registered()
	require.Equal(t, updates+1, h.idp.Calls(oidcprovider.OpUpdate), "a client registered before gets the fields once")
	require.Equal(t, "https://"+appHost+backchannelLogoutPath, h.idp.Clients()[p.Status.ClientID].BackchannelLogoutURI)
	h.registered()
	require.Equal(t, updates+1, h.idp.Calls(oidcprovider.OpUpdate), "nothing to send again")
}

// An add-on provider's client names the edge its engine reaches, sent again when that edge changes, and none where its
// engine reaches nothing (ADR-0377 Decision 5).
func TestBclRegistrationOfAnAddonProvider(t *testing.T) {
	t.Parallel()
	h := registeredHarness(t, oidcprovider.Options{BackchannelLogout: true})
	edge := "http://10.63.0.1:8080"
	h.rec.engine = func() string { return edge }
	p, _ := h.registered()
	logoutURI := func() string { return h.idp.Clients()[p.Status.ClientID].BackchannelLogoutURI }
	require.Equal(t, edge+backchannelLogoutPath, logoutURI())

	edge = "http://10.63.0.1:8081" // a new port after a start
	h.registered()
	require.Equal(t, edge+backchannelLogoutPath, logoutURI())

	edge = ""
	h.registered()
	require.Empty(t, logoutURI(), "no URI where the engine reaches nothing")
}

func TestLogoutURI(t *testing.T) {
	t.Parallel()
	callbacks := []string{"https://a.example.com" + callbackPath, "https://b.example.com" + callbackPath}
	edge := func(base string) *Reconciler {
		return NewReconciler(ReconcilerDeps{EngineEdge: func() string { return base }})
	}
	supported := discovery{BackchannelLogoutSupported: true}
	require.Empty(t, edge("").logoutURI(discovery{}, "", callbacks), "the provider sends no logout tokens")
	require.Empty(t, edge("").logoutURI(supported, "", nil), "no host signs in")
	require.Equal(t, "https://a.example.com"+backchannelLogoutPath, edge("").logoutURI(supported, "", callbacks))
	require.Empty(t, edge("").logoutURI(supported, "10.63.0.9:8080", callbacks), "an engine that reaches nothing")
	require.Equal(t, "http://10.63.0.1:8080"+backchannelLogoutPath, edge("http://10.63.0.1:8080").logoutURI(supported, "10.63.0.9:8080", callbacks))
}

// A provider whose revocations Function is missing is not Ready until it exists (ADR-0377 Decision 6).
func TestOidcProviderRevocationsFunctionNotFound(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, revocationsFn, newFakeRevocations())
	p := h.pass(sso)
	require.Equal(t, v1.ConditionFalse, condition(p, condReady).Status)
	require.Equal(t, ReasonRevocationsFunctionNotFound, condition(p, condReady).Reason)

	obj, ok := v1.NewObject(v1.KindFunction)
	require.True(t, ok)
	fn := obj.(*v1.Function)
	fn.Name, fn.Namespace, fn.ResourceGroup = revocationsFn, staging, "rg1"
	h.seed(fn)
	require.Equal(t, v1.ConditionTrue, condition(h.pass(sso), condReady).Status)
}

// oracle: docs/design/oidc/backchannel-logout.fizz#ARecordOutlivesItsToken
func TestRevocationOutlivesTheLongestToken(t *testing.T) {
	t.Parallel()
	require.GreaterOrEqual(t, revocationRetention, 86400*time.Second, "rauthy's longest client token lifetime")
	x := newRevocations(nil)
	k, t0 := providerKey{staging, sso}, time.Now()
	x.apply(k, Revocation{SID: "s", ExpiresAt: t0.Add(revocationRetention)}, t0)
	require.True(t, x.revoked(k, "s", "", t0, t0.Add(revocationRetention-time.Second)), "while the longest token lives")
	require.False(t, x.revoked(k, "s", "", t0, t0.Add(revocationRetention)), "forgotten once no token can carry it")
}

// oracle: docs/design/oidc/backchannel-logout.fizz#NoAcknowledgedRevocationServed
// The read-back merges into the index: a delivery applied while it reads is kept (the model's refill-replaces).
func TestReadBackMergesWhatADeliveryApplied(t *testing.T) {
	t.Parallel()
	fake := newFakeRevocations()
	x := newRevocations(functionStore{store: nil, caller: fake})
	k, now := providerKey{staging, sso}, time.Now()
	fake.onList = func() { x.apply(k, Revocation{SID: "meanwhile", ExpiresAt: now.Add(time.Hour)}, now) }
	x.store = storeFunc(func(ctx context.Context, after string) ([]Revocation, string, error) {
		body, err := fake.Call(ctx, staging, revocationsFn, eventList, "", []byte(`{"after":"`+after+`"}`), listReplyLimit)
		if err != nil {
			return nil, "", err
		}
		var page struct {
			Records []Revocation `json:"records"`
			Next    string       `json:"next"`
		}
		require.NoError(t, json.Unmarshal(body, &page))
		return page.Records, page.Next, nil
	})
	require.NoError(t, x.ready(context.Background(), k, revocationsFn, func() time.Time { return now }))
	require.True(t, x.revoked(k, "meanwhile", "", now, now), "the delivery survives the read-back")
}

// storeFunc is a RevocationStore whose List is the function, for a test of the index alone.
type storeFunc func(ctx context.Context, after string) ([]Revocation, string, error)

func (f storeFunc) Keep(context.Context, v1.NamespaceName, v1.ObjectName, Revocation) error {
	return nil
}
func (f storeFunc) List(ctx context.Context, _ v1.NamespaceName, _ v1.ObjectName, after string) ([]Revocation, string, error) {
	return f(ctx, after)
}

// A subject's cutoff signs out the sessions issued at or before it, its own second included (ADR-0377 Decision 4).
func TestSubjectCutoffIsInclusive(t *testing.T) {
	t.Parallel()
	x := newRevocations(nil)
	k, now := providerKey{staging, sso}, time.Now()
	cut := now.Add(-time.Minute).Truncate(time.Second)
	x.apply(k, Revocation{Sub: "u", Before: cut, ExpiresAt: now.Add(time.Hour)}, now)
	require.True(t, x.revoked(k, "", "u", cut, now), "issued in the cutoff's second")
	require.True(t, x.revoked(k, "", "u", cut.Add(-time.Second), now))
	require.False(t, x.revoked(k, "", "u", cut.Add(time.Second), now), "issued after the cutoff")
	require.False(t, x.revoked(k, "", "v", cut, now), "another subject")
}
