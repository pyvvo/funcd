package oidc

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/edge/router"
	"github.com/pyvvo/funcd/internal/ownedstore"
	"github.com/pyvvo/funcd/internal/testkit/oidcprovider"
)

// The ADR-0376 scenarios: the namespace staging, the OIDCProvider sso with client.registration, and the App notes, which
// declares the OIDCClient notes, shown as Notes, and the Route notes on notes.example.com, whose stance names sso and
// notes.
const (
	notes                       = v1.ObjectName("notes")
	notesHost                   = "notes.example.com"
	notesCallback               = "https://" + notesHost + callbackPath
	wwwHost                     = "www.example.com"
	wwwCallback                 = "https://" + wwwHost + callbackPath
	notesTitle                  = "Notes"
	notesSecret   v1.ObjectName = notes
)

func clientStance(provider, client v1.ObjectName) *v1.RouteAuth {
	return &v1.RouteAuth{Mode: v1.AuthOIDC, Provider: provider, Client: client}
}

// notesApp is the scenarios' App.
func notesApp() *v1.App {
	a := &v1.App{TypeMeta: v1.TypeMeta{APIVersion: v1.KindApp.GVK().APIVersion(), Kind: v1.KindApp}}
	a.Name, a.Namespace, a.ResourceGroup = "notes", staging, "rg1"
	a.Spec.OIDCClients = []v1.AppOIDCClient{{Name: notes, OIDCClientSpec: v1.OIDCClientSpec{Provider: sso, DisplayName: notesTitle}}}
	a.Spec.Routes = []v1.AppRoute{{Name: notes, RouteSpec: v1.RouteSpec{Host: notesHost, Auth: clientStance(sso, notes),
		Rules: []v1.RouteRule{{Path: "/", Backend: v1.RouteBackend{Function: "app"}}}}}}
	return a
}

// deploy writes a's parts, as the App reconciler does, and serves notes.example.com with the Route's stance.
func (h *harness) deploy(a *v1.App) {
	h.t.Helper()
	for _, p := range a.Parts() {
		h.seed(p)
	}
	h.setStance(notesHost, router.OIDCAuth{Provider: sso, Client: notes})
}

func (h *harness) oidcClient(name v1.ObjectName) *v1.OIDCClient {
	h.t.Helper()
	obj, err := h.st.Get(h.ctx, v1.KindOIDCClient.GVK(), staging, name)
	require.NoError(h.t, err)
	return obj.(*v1.OIDCClient)
}

// passClient runs one reconciler pass over the OIDCClient name.
func (h *harness) passClient(name v1.ObjectName) *v1.OIDCClient {
	h.t.Helper()
	_, err := h.rec.Reconcile(h.ctx, controller.Request{GVK: v1.KindOIDCClient.GVK(), Namespace: staging, Name: name})
	require.NoError(h.t, err)
	return h.oidcClient(name)
}

// clientReady runs a pass over the OIDCClient name and requires it Ready with its Secret holding the client.
func (h *harness) clientReady(name v1.ObjectName) *v1.OIDCClient {
	h.t.Helper()
	c := h.passClient(name)
	require.Equal(h.t, v1.ConditionTrue, condition(c, condReady).Status, "%+v", condition(c, condReady))
	require.Equal(h.t, ReasonClientReady, condition(c, condReady).Reason)
	require.NotEmpty(h.t, c.Status.ClientID)
	require.Equal(h.t, c.Status.ClientID, string(h.secret(c.ClientSecretName()).Spec.Data[keyClientID]))
	return c
}

// redirectsWith requires a navigation on host to go to the provider with clientID and the host's callback.
func (h *harness) redirectsWith(host, clientID string) {
	h.t.Helper()
	resp, _ := h.get(http.MethodGet, h.appURL(host, "/"), navigate())
	require.Equal(h.t, http.StatusFound, resp.StatusCode)
	to, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(h.t, err)
	require.Equal(h.t, clientID, to.Query().Get("client_id"))
	require.Equal(h.t, "https://"+host+callbackPath, to.Query().Get("redirect_uri"))
}

// signsInOn signs a fresh browser in on host and requires the next navigation to reach the app.
func (h *harness) signsInOn(host string) {
	h.t.Helper()
	h.browser.Jar = newCookieJar(h.t)
	require.Equal(h.t, "/", h.signIn(host, "/").Header.Get("Location"))
	got, _ := h.get(http.MethodGet, h.appURL(host, "/"), navigate())
	require.Equal(h.t, http.StatusOK, got.StatusCode, "the signed-in browser reaches the app on %s", host)
}

// scenario: oidc-app-client
func TestScenarioOidcAppClient(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withRegistration(true, nil)
	h.deploy(notesApp())

	c := h.clientReady(notes)
	require.Equal(t, []string{notesCallback}, c.Status.Callbacks)
	registered := h.idp.Clients()[c.Status.ClientID]
	require.Equal(t, notesTitle, registered.Name, "client_name is the display name")
	require.Equal(t, []string{notesCallback}, registered.RedirectURIs)
	sec := h.secret(notesSecret)
	require.True(t, ownedstore.Marked(sec.OwnerReferences, c), "the Secret is the client's own")
	controllerRef, ok := v1.ControllerOf(sec.OwnerReferences)
	require.True(t, ok)
	require.Equal(t, v1.KindOIDCClient, controllerRef.Kind, "collected with the client")

	h.redirectsWith(notesHost, c.Status.ClientID)
	h.signsInOn(notesHost)
	_, claims := principalOf(t, h.last())
	require.Contains(t, string(claims["aud"]), c.Status.ClientID, "the ID token was issued to the client")
}

// scenario: oidc-provider-client-unchanged
func TestScenarioOidcProviderClientUnchanged(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withRegistration(true, nil)
	h.seed(routeOf("www", wwwHost, oidcStance(sso), "/"))
	h.deploy(notesApp())

	p, _ := h.registered()
	require.Equal(t, []string{wwwCallback}, p.Status.Callbacks)
	require.Equal(t, []string{wwwCallback}, h.idp.Clients()[p.Status.ClientID].RedirectURIs, "not notes.example.com")
	c := h.clientReady(notes)
	require.NotEqual(t, p.Status.ClientID, c.Status.ClientID)

	h.redirectsWith(wwwHost, p.Status.ClientID)
	h.signsInOn(wwwHost)
	h.signsInOn(notesHost)
}

// scenario: oidc-only-app-clients
func TestScenarioOidcOnlyAppClients(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withRegistration(true, nil)
	h.deploy(notesApp())

	p := h.pass(sso)
	require.Equal(t, v1.PhasePending, p.Status.Phase)
	require.Equal(t, ReasonUnused, condition(p, condReady).Reason, "sso never registered a client")
	require.Zero(t, h.idp.Calls(oidcprovider.OpRegister))
	h.clientReady(notes)
	h.signsInOn(notesHost)

	www := h.seed(routeOf("www", wwwHost, oidcStance(sso), "/"))
	h.registered()
	require.NoError(t, h.st.Delete(h.ctx, v1.KindRoute.GVK(), staging, www.GetObjectMeta().Name, ""))
	p = h.pass(sso)
	require.Equal(t, v1.ConditionTrue, condition(p, condReady).Status, "sso keeps its client")
	require.Equal(t, v1.ConditionFalse, condition(p, v1.ConditionClientSynced).Status)
	require.Equal(t, ReasonUnused, condition(p, v1.ConditionClientSynced).Reason)
	h.clientReady(notes)
	h.signsInOn(notesHost)
}

// ADR-0376 Decision 5: a client waits, Pending, while its provider is missing (ProviderNotFound) or fails a check of
// ADR-0335 Decision 10 other than ClientSecretMissing (ProviderNotReady, naming it); ClientSecretMissing, the
// provider's own client's, holds no client back.
func TestOidcClientWaitsForItsProvider(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.deploy(notesApp())
	c := h.passClient(notes)
	require.Equal(t, v1.PhasePending, c.Status.Phase)
	require.Equal(t, router.ReasonProviderNotFound, condition(c, condReady).Reason)

	h.seed(secretOf(appSession, map[string][]byte{keySessionKey: sessionKey()[:16]}))
	h.seed(providerOf(sso, h.idp.Issuer(), v1.OIDCProviderClient{CredentialsSecret: "missing"}, appSession))
	c = h.passClient(notes)
	require.Equal(t, ReasonProviderNotReady, condition(c, condReady).Reason)
	require.Contains(t, condition(c, condReady).Message, ReasonSessionKeyInvalid, "the message names the provider's check")
	require.Zero(t, h.idp.Calls(oidcprovider.OpRegister))

	key := h.secret(appSession)
	key.Spec.Data[keySessionKey] = sessionKey()
	h.update(key)
	require.Equal(t, ReasonClientSecretMissing, condition(h.pass(sso), condReady).Reason, "sso has no usable client of its own")
	h.clientReady(notes)
	h.signsInOn(notesHost)
}

// ADR-0376 Decision 5: a discovery with no registration_endpoint is RegistrationFailed.
func TestOidcClientRegistrationNeedsAnEndpoint(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{idp: oidcprovider.Options{NoRegistration: true}})
	h.withRegistration(true, nil)
	h.deploy(notesApp())
	c := h.passClient(notes)
	require.Equal(t, v1.PhasePending, c.Status.Phase)
	require.Equal(t, ReasonRegistrationFailed, condition(c, condReady).Reason)
	require.Contains(t, condition(c, condReady).Message, "registration_endpoint")
}

// ADR-0376 Decision 5: a client's registration sends the provider's client.registration.tokenSecret.
func TestOidcClientSendsTheProvidersRegistrationToken(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{idp: oidcprovider.Options{RegistrationToken: "t0ken"}})
	h.seed(secretOf("reg", map[string][]byte{keyTokenSecret: []byte("t0ken")}))
	h.withRegistration(true, func(p *v1.OIDCProvider) { p.Spec.Client.Registration.TokenSecret = "reg" })
	h.deploy(notesApp())
	h.clientReady(notes)
}

// ADR-0376 Decision 5: a pass sends the PUT when the read's client_name is not the wanted one, for an OIDCClient and for
// a provider's own client; a read that leaves client_name out triggers nothing.
func TestOidcClientNameFollowsTheRead(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withRegistration(true, nil)
	h.seed(routeOf("www", wwwHost, oidcStance(sso), "/"))
	h.deploy(notesApp())
	p, _ := h.registered()
	c := h.clientReady(notes)
	rename := func(id, name string) {
		snapshot := h.idp.Snapshot()
		cl := snapshot[id]
		cl.Name = name
		snapshot[id] = cl
		h.idp.Restore(snapshot)
	}

	updates := h.idp.Calls(oidcprovider.OpUpdate)
	rename(c.Status.ClientID, "")
	h.passClient(notes)
	rename(p.Status.ClientID, "")
	h.pass(sso)
	require.Equal(t, updates, h.idp.Calls(oidcprovider.OpUpdate), "a read with no client_name sends no PUT")

	rename(c.Status.ClientID, "Renamed by hand")
	h.passClient(notes)
	require.Equal(t, updates+1, h.idp.Calls(oidcprovider.OpUpdate))
	require.Equal(t, notesTitle, h.idp.Clients()[c.Status.ClientID].Name)
	rename(p.Status.ClientID, "Renamed by hand")
	h.pass(sso)
	require.Equal(t, updates+2, h.idp.Calls(oidcprovider.OpUpdate), "a provider's own client too")
	require.Equal(t, "funcd staging sso", h.idp.Clients()[p.Status.ClientID].Name)
}

// ADR-0376 Decision 4: a host whose stance names a client signs in with it or not at all: a missing client, one of
// another provider or one that holds no usable client answers 503, never with the provider's own client.
func TestOidcClientHostNeverFallsBackToTheProvidersClient(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withClient(nil)
	h.setStance(appHost, router.OIDCAuth{Provider: sso, Client: notes})
	unavailable := func(why string) {
		t.Helper()
		resp, _ := h.get(http.MethodGet, h.appURL(appHost, "/"), navigate())
		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, why)
	}
	unavailable("the client does not exist")
	other := &v1.OIDCClient{TypeMeta: v1.TypeMeta{APIVersion: v1.KindOIDCClient.GVK().APIVersion(), Kind: v1.KindOIDCClient}}
	other.Name, other.Namespace, other.ResourceGroup = notes, staging, "rg1"
	other.Spec.Provider = "public"
	h.seed(other)
	unavailable("the client is another provider's")
	other = h.oidcClient(notes)
	other.Spec.Provider = sso
	h.update(other)
	unavailable("the client holds no usable client yet")
	h.seed(secretOf(notesSecret, map[string][]byte{keyClientID: []byte(appClient), keyClientSecret: []byte(appSecret)}))
	unavailable("a Secret the client does not own")
	require.Zero(t, h.reached())
}

// ADR-0376 Decision 4 with ADR-0336 Decision 4: a sign-in that read the client's old secret succeeds on its retry once
// the client's new one is stored.
func TestOidcClientRotateRetry(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withRegistration(true, nil)
	h.deploy(notesApp())
	before := h.clientReady(notes)
	old := string(h.secret(notesSecret).Spec.Data[keyClientSecret])

	callback := h.startSignIn(notesHost, "/")
	var rotated error
	h.idp.BeforeNextToken(func() {
		obj, err := h.st.Get(h.ctx, v1.KindOIDCClient.GVK(), staging, notes)
		if rotated = err; err != nil {
			return
		}
		c := obj.(*v1.OIDCClient)
		c.Spec.Rotate++
		if _, rotated = h.st.Update(h.ctx, c); rotated == nil {
			_, rotated = h.rec.Reconcile(h.ctx, controller.Request{GVK: v1.KindOIDCClient.GVK(), Namespace: staging, Name: notes})
		}
	})
	resp, body := h.get(http.MethodGet, callback, nil)
	require.NoError(t, rotated)
	require.Equal(t, http.StatusFound, resp.StatusCode, "the sign-in succeeds on its retry: %s", body)
	stored := string(h.secret(notesSecret).Spec.Data[keyClientSecret])
	require.NotEqual(t, old, stored)
	require.Equal(t, stored, h.idp.Clients()[before.Status.ClientID].Secret)
	require.Equal(t, int64(1), h.oidcClient(notes).Status.ObservedRotate)
	require.Equal(t, 2, h.idp.Calls(oidcprovider.OpToken), "the old secret was refused, the new one redeemed the code")
}
