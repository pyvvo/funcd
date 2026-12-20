package oidc

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/internal/testkit/oidcprovider"
)

// The ADR-0378 scenarios: an App asks the edge for a fresh sign-in at the provider.

// freshSignIn opens /.auth/login on host with query and returns where it sends the browser.
func (h *harness) freshSignIn(host, query string) *http.Response {
	h.t.Helper()
	resp, _ := h.get(http.MethodGet, h.appURL(host, LoginPath+"?"+query), navigate())
	return resp
}

// finish follows a redirect to the provider and back, and returns the callback's answer.
func (h *harness) finish(location string) (*http.Response, string) {
	h.t.Helper()
	resp, body := h.get(http.MethodGet, h.toProvider(location), nil)
	require.Equal(h.t, http.StatusFound, resp.StatusCode, "the provider answers: %s", body)
	return h.get(http.MethodGet, resp.Header.Get("Location"), nil)
}

// authTime is the signed-in principal's auth_time claim at the app's last request.
func (h *harness) authTime() int64 {
	h.t.Helper()
	_, claims := principalOf(h.t, h.last())
	var at int64
	require.NoError(h.t, json.Unmarshal(claims["auth_time"], &at), "the principal carries auth_time")
	return at
}

func authTimeAgo(d time.Duration) func(*oidcprovider.Claims) {
	at := time.Now().Add(-d).Unix()
	return func(c *oidcprovider.Claims) { c.AuthTime = at }
}

// scenario: fresh-sign-in-prompt
func TestScenarioFreshSignInPrompt(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, "", nil)
	h.idp.EditIDTokens(authTimeAgo(time.Hour))
	h.signedInOn(appHost)
	old := h.authTime()

	resp := h.freshSignIn(appHost, "return=/notes/7/delete")
	require.Equal(t, http.StatusFound, resp.StatusCode)
	to, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "login", to.Query().Get("prompt"))
	require.False(t, to.Query().Has("max_age"))

	h.idp.EditIDTokens(authTimeAgo(0))
	back, body := h.finish(resp.Header.Get("Location"))
	require.Equal(t, http.StatusFound, back.StatusCode, body)
	require.Equal(t, "/notes/7/delete", back.Header.Get("Location"))
	require.Equal(t, "login", h.idp.LastAuthorization().Get("prompt"), "the provider got prompt=login")
	got, _ := h.get(http.MethodGet, h.appURL(appHost, "/notes/7/delete"), navigate())
	require.Equal(t, http.StatusOK, got.StatusCode)
	require.Greater(t, h.authTime(), old, "the session's ID token carries a recent auth_time")
}

// scenario: fresh-sign-in-max-age
func TestScenarioFreshSignInMaxAge(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, "", nil)
	h.signedInOn(appHost)

	resp := h.freshSignIn(appHost, "max_age=300&return=/")
	to, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "300", to.Query().Get("max_age"))
	require.False(t, to.Query().Has("prompt"))
	h.idp.EditIDTokens(authTimeAgo(time.Hour))
	back, body := h.finish(resp.Header.Get("Location"))
	require.Equal(t, http.StatusUnauthorized, back.StatusCode, "a stale auth_time is refused")
	require.Contains(t, body, "older than max_age")

	h.idp.EditIDTokens(func(c *oidcprovider.Claims) { c.AuthTime = 0 })
	back, body = h.finish(h.freshSignIn(appHost, "max_age=300&return=/").Header.Get("Location"))
	require.Equal(t, http.StatusUnauthorized, back.StatusCode, "a missing auth_time is refused")
	require.Contains(t, body, "no auth_time")

	h.idp.EditIDTokens(authTimeAgo(10 * time.Second))
	back, body = h.finish(h.freshSignIn(appHost, "max_age=300&return=/").Header.Get("Location"))
	require.Equal(t, http.StatusFound, back.StatusCode, body)

	for _, bad := range []string{"-1", "86401", "x", ""} {
		require.Equal(t, http.StatusBadRequest, h.freshSignIn(appHost, "max_age="+bad).StatusCode, "max_age=%q", bad)
	}
	require.Equal(t, http.StatusFound, h.freshSignIn(appHost, "max_age=86400").StatusCode)
}

// scenario: fresh-sign-in-stays-elsewhere
func TestScenarioFreshSignInStaysElsewhere(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, "", nil)
	h.signedInOn(appHost, otherHost)
	other := h.browser.Jar.Cookies(&url.URL{Scheme: "https", Host: otherHost})

	back, body := h.finish(h.freshSignIn(appHost, "return=/").Header.Get("Location"))
	require.Equal(t, http.StatusFound, back.StatusCode, body)
	require.Equal(t, other, h.browser.Jar.Cookies(&url.URL{Scheme: "https", Host: otherHost}), "the other host's session is unchanged")
	require.Equal(t, http.StatusOK, h.navigates(otherHost))
}

// scenario: fresh-sign-in-cancelled
func TestScenarioFreshSignInCancelled(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, "", nil)
	h.signedInOn(appHost)

	h.idp.DenyNext("access_denied")
	back, _ := h.finish(h.freshSignIn(appHost, "return=/").Header.Get("Location"))
	require.Equal(t, http.StatusUnauthorized, back.StatusCode)
	require.Equal(t, http.StatusOK, h.navigates(appHost), "the earlier session still signs requests in")
}

// scenario: fresh-sign-in-return-limited
func TestScenarioFreshSignInReturnLimited(t *testing.T) {
	t.Parallel()
	h := bclHarness(t, "", nil)
	h.signedInOn(appHost)
	for _, ret := range []string{"https://evil.example/x", "//evil.example/x", "/.auth/logout", ""} {
		back, body := h.finish(h.freshSignIn(appHost, "return="+url.QueryEscape(ret)).Header.Get("Location"))
		require.Equal(t, http.StatusFound, back.StatusCode, body)
		require.Equal(t, "/", back.Header.Get("Location"), "return %q lands on /", ret)
	}
}
