package oidc

import (
	"bytes"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/ownedstore"
)

// generatedSession is the Secret funcd generates for sso, which has no sessionSecret (ADR-0375 Decision 1).
const generatedSession v1.ObjectName = "sso-session"

// withGeneratedKey seeds sso with a client made by hand and no sessionSecret, and no session Secret.
func (h *harness) withGeneratedKey() *v1.OIDCProvider {
	h.t.Helper()
	h.seed(secretOf(appCreds, map[string][]byte{keyClientID: []byte(appClient), keyClientSecret: []byte(appSecret)}))
	h.idp.AddClient(appClient, appSecret, "https://"+appHost+callbackPath)
	return h.seed(providerOf(sso, h.idp.Issuer(), v1.OIDCProviderClient{CredentialsSecret: appCreds}, "")).(*v1.OIDCProvider)
}

// signedInGet sends a navigation on appHost with the browser's cookies and returns its status.
func (h *harness) signedInGet() int {
	h.t.Helper()
	resp, _ := h.get(http.MethodGet, h.appURL(appHost, "/"), navigate())
	return resp.StatusCode
}

// scenario: oidc-session-key-generated
func TestScenarioOidcSessionKeyGenerated(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withGeneratedKey()
	p := h.pass(sso)
	require.Equal(t, generatedSession, p.SessionSecretName())
	require.Equal(t, v1.ConditionTrue, condition(p, condReady).Status, condition(p, condReady).Message)
	sec := h.secret(generatedSession)
	require.Len(t, sec.Spec.Data[keySessionKey], sessionKeyBytes)
	require.True(t, ownedstore.Marked(sec.OwnerReferences, p), "owned by the provider")

	h.signIn(appHost, "/")
	require.Equal(t, http.StatusOK, h.signedInGet(), "the next call opens the session cookie")
}

// scenario: oidc-session-key-kept
func TestScenarioOidcSessionKeyKept(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withGeneratedKey()
	h.pass(sso)
	key := h.secret(generatedSession).Spec.Data[keySessionKey]
	h.signIn(appHost, "/")

	h.pass(sso)
	h.gate = New(Deps{Store: h.st, CallbackURL: func(host string) string { return "https://" + host + callbackPath },
		HTTPS: h.https, BackChannel: h.idp.Transport(), Addons: h.addons, Logger: slog.New(slog.DiscardHandler)})
	h.gate.clock = h.clock
	require.True(t, bytes.Equal(key, h.secret(generatedSession).Spec.Data[keySessionKey]), "no pass replaces the key")
	require.Equal(t, http.StatusOK, h.signedInGet(), "a session made before a restart stays valid")
}

// scenario: oidc-session-key-not-owned
func TestScenarioOidcSessionKeyNotOwned(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	foreign := sessionKey()
	h.seed(secretOf(generatedSession, map[string][]byte{keySessionKey: foreign}))
	h.withGeneratedKey()
	p := h.pass(sso)
	c := condition(p, condReady)
	require.Equal(t, v1.ConditionFalse, c.Status)
	require.Equal(t, ReasonSecretNotOwned, c.Reason, c.Message)
	require.Contains(t, c.Message, string(generatedSession))
	sec := h.secret(generatedSession)
	require.True(t, bytes.Equal(foreign, sec.Spec.Data[keySessionKey]), "the Secret is left alone")
	require.False(t, ownedstore.Marked(sec.OwnerReferences, p))
	require.Equal(t, http.StatusServiceUnavailable, h.signedInGet(), "app answers 503")
	require.Zero(t, h.reached(), "no cookie is sealed with the foreign key, and nothing reaches the app")
}

// scenario: oidc-session-key-renewed
func TestScenarioOidcSessionKeyRenewed(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withGeneratedKey()
	h.pass(sso)
	old := h.secret(generatedSession).Spec.Data[keySessionKey]
	h.signIn(appHost, "/")
	require.Equal(t, http.StatusOK, h.signedInGet())

	require.NoError(t, h.st.Delete(h.ctx, v1.KindSecret.GVK(), staging, generatedSession, ""))
	require.Equal(t, http.StatusServiceUnavailable, h.signedInGet(), "no key until the next pass")
	src, err := read(h.ctx, h.st, h.addons, staging, sso)
	require.NoError(t, err)
	_, cerr := src.check()
	require.NotNil(t, cerr, "the edge's check refuses the absent Secret")
	require.Equal(t, ReasonSessionSecretMissing, cerr.reason)
	require.Contains(t, cerr.message, string(generatedSession))
	p := h.pass(sso)
	require.Equal(t, v1.ConditionTrue, condition(p, condReady).Status)
	renewed := h.secret(generatedSession).Spec.Data[keySessionKey]
	require.Len(t, renewed, sessionKeyBytes)
	require.False(t, bytes.Equal(old, renewed), "a new key")
	require.Equal(t, http.StatusFound, h.signedInGet(), "every session of sso ended: the navigation goes to the provider")
}

// scenario: oidc-session-key-set
func TestScenarioOidcSessionKeySet(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withClient(func(p *v1.OIDCProvider) { p.Spec.SessionSecret = "keys" })
	p := h.pass(sso)
	c := condition(p, condReady)
	require.Equal(t, ReasonSessionSecretMissing, c.Reason, "a set sessionSecret is ADR-0335's: %s", c.Message)
	_, err := h.st.Get(h.ctx, v1.KindSecret.GVK(), staging, "keys")
	require.Equal(t, fault.NotFound, fault.KindOf(err), "funcd writes no Secret for a set sessionSecret")

	h.seed(secretOf("keys", map[string][]byte{keySessionKey: sessionKey()[:16]}))
	require.Equal(t, ReasonSessionKeyInvalid, condition(h.pass(sso), condReady).Reason)
}

// scenario: oidc-session-key-collected
func TestScenarioOidcSessionKeyCollected(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{})
	h.withGeneratedKey()
	p := h.pass(sso)
	var controllerRef *v1.OwnerReference
	for _, r := range h.secret(generatedSession).OwnerReferences {
		if r.Controller {
			controllerRef = &r
		}
	}
	require.NotNil(t, controllerRef, "the owner collector's pair (OIDCProvider, Secret) follows the controller reference")
	require.Equal(t, v1.KindOIDCProvider, controllerRef.Kind)
	require.Equal(t, p.Name, controllerRef.Name)
	require.Equal(t, p.UID, controllerRef.UID)
	require.True(t, controllerRef.BlockOwnerDeletion)
}
