package oidc

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/testkit/oidcprovider"
)

// The tests of /.auth/logout ending the provider's session too (#1628).

const appRoot = "https://" + appHost + "/"

func registeredHarness(t *testing.T, idp oidcprovider.Options) *harness {
	idp.Plain, idp.Public, idp.Path = true, "https://login.example.com", "/auth/v1"
	h := newHarness(t, harnessOptions{idp: idp, callback: func(*harness) func(string) string { return Callbacks{Scheme: "https"}.URL }})
	h.addons.set(AddonObject{Name: "login", Address: h.idp.Addr()})
	h.withRegistration(false, func(p *v1.OIDCProvider) { p.Spec.Addon = "login" })
	return h
}

// logoutOn opens /.auth/logout on host with the browser's cookies and returns where it sends the browser.
func (h *harness) logoutOn(host string) *url.URL {
	h.t.Helper()
	req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, h.appURL(host, logoutPath), nil)
	require.NoError(h.t, err)
	resp, err := h.browser.Do(req)
	require.NoError(h.t, err)
	_ = resp.Body.Close()
	require.Equal(h.t, http.StatusFound, resp.StatusCode)
	for _, c := range resp.Cookies() {
		require.Equal(h.t, -1, c.MaxAge, "%s is cleared", c.Name)
	}
	to, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(h.t, err)
	return to
}

// A sign-out of a session of a client funcd registered sends the browser to the provider's end_session_endpoint with
// the client, the ID token and the host's root, which funcd registered with the client; funcd's session is gone.
func TestOidcLogoutEndsTheProvidersSession(t *testing.T) {
	t.Parallel()
	h := registeredHarness(t, oidcprovider.Options{})
	p, _ := h.registered()
	require.Equal(t, appRoot, h.idp.Clients()[p.Status.ClientID].PostLogoutRedirectURI, "registered with the client")
	h.signsIn()

	to := h.logoutOn(appHost)
	require.Equal(t, "https://login.example.com/auth/v1/logout", to.Scheme+"://"+to.Host+to.Path)
	q := to.Query()
	require.Equal(t, p.Status.ClientID, q.Get("client_id"))
	require.Equal(t, appRoot, q.Get("post_logout_redirect_uri"))
	payload, err := tokenPayload(q.Get("id_token_hint"))
	require.NoError(t, err, "the hint is the session's ID token")
	require.Contains(t, string(payload), p.Status.ClientID)
	got, _ := h.get(http.MethodGet, h.appURL(appHost, "/"), navigate())
	require.Equal(t, http.StatusFound, got.StatusCode, "signed out of funcd")
}

// Once the ID token has expired, which the provider refuses as a hint, the sign-out names only the client: the provider
// asks to confirm and ends its session, staying on its own page.
func TestOidcLogoutAfterTheTokenExpiredNamesOnlyTheClient(t *testing.T) {
	t.Parallel()
	h := registeredHarness(t, oidcprovider.Options{})
	p, _ := h.registered()
	h.signsIn()
	h.clock.Advance(time.Hour)

	q := h.logoutOn(appHost).Query()
	require.Equal(t, url.Values{"client_id": {p.Status.ClientID}}, q)
}

// A provider that names no end_session_endpoint keeps the sign-out on funcd's side, as does a client made by hand,
// which may not list the address (TestScenarioOidcLogout).
func TestOidcLogoutWithoutEndSessionStaysOnTheHost(t *testing.T) {
	t.Parallel()
	h := registeredHarness(t, oidcprovider.Options{NoEndSession: true})
	h.registered()
	h.signsIn()
	require.Equal(t, "/", h.logoutOn(appHost).String())
}

// An App's own client: the sign-out names the OIDCClient that signs the host in, not the provider's own client.
func TestOidcLogoutNamesTheHostsOIDCClient(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withRegistration(true, nil)
	h.deploy(notesApp())
	c := h.clientReady(notes)
	require.Equal(t, "https://"+notesHost+"/", h.idp.Clients()[c.Status.ClientID].PostLogoutRedirectURI)
	h.signsInOn(notesHost)

	q := h.logoutOn(notesHost).Query()
	require.Equal(t, c.Status.ClientID, q.Get("client_id"))
	require.Equal(t, "https://"+notesHost+"/", q.Get("post_logout_redirect_uri"))
	require.NotEmpty(t, q.Get("id_token_hint"))
}

// A client registered before funcd sent where a sign-out returns gets the address on the next pass, once.
func TestOidcRegisteredClientGainsItsSignOutAddressOnce(t *testing.T) {
	t.Parallel()
	h := registeredHarness(t, oidcprovider.Options{})
	p, _ := h.registered()
	clients := h.idp.Clients()
	old := clients[p.Status.ClientID]
	old.PostLogoutRedirectURI = ""
	clients[p.Status.ClientID] = old
	h.idp.Restore(clients)
	updates := h.idp.Calls(oidcprovider.OpUpdate)

	h.pass(sso)
	require.Equal(t, appRoot, h.idp.Clients()[p.Status.ClientID].PostLogoutRedirectURI)
	require.Equal(t, updates+1, h.idp.Calls(oidcprovider.OpUpdate))
	h.pass(sso)
	require.Equal(t, updates+1, h.idp.Calls(oidcprovider.OpUpdate), "a read that names it triggers nothing")
}

// A host that the browser names with its port, as funcdctl dev's localhost:8789, returns to its root after a sign-out:
// the callback the check compares is built from the host without its port, as the sign-in builds it.
func TestOidcLogoutReturnsOnAHostNamedWithItsPort(t *testing.T) {
	t.Parallel()
	h := registeredHarness(t, oidcprovider.Options{})
	h.registered()
	h.signsIn()
	q := h.logoutOn(appHost + ":8443").Query()
	require.Equal(t, appRoot, q.Get("post_logout_redirect_uri"))
	require.NotEmpty(t, q.Get("id_token_hint"))
}
