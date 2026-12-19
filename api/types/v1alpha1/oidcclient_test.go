package v1alpha1

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
)

func oidcClient(mutate func(*OIDCClient)) *OIDCClient {
	c := &OIDCClient{TypeMeta: typeMetaFor(KindOIDCClient)}
	c.Name, c.Namespace, c.ResourceGroup = "notes", "staging", "rg1"
	c.Spec = OIDCClientSpec{Provider: "sso", DisplayName: "Notes"}
	if mutate != nil {
		mutate(c)
	}
	return c
}

// ADR-0376 Decision 1: the kind's shape.
func TestOIDCClientValidate(t *testing.T) {
	t.Parallel()
	require.NoError(t, oidcClient(nil).Validate())
	require.NoError(t, oidcClient(func(c *OIDCClient) { c.Spec.DisplayName = strings.Repeat("é", maxOIDCClientDisplayName) }).Validate(),
		"100 characters, counted as characters")
	for why, mutate := range map[string]func(*OIDCClient){
		"no provider":             func(c *OIDCClient) { c.Spec.Provider = "" },
		"a bad provider":          func(c *OIDCClient) { c.Spec.Provider = "Not_A_Label" },
		"a bad Secret name":       func(c *OIDCClient) { c.Spec.CredentialSecretName = "Not_A_Label" },
		"a long display name":     func(c *OIDCClient) { c.Spec.DisplayName = strings.Repeat("a", maxOIDCClientDisplayName+1) },
		"a negative rotate":       func(c *OIDCClient) { c.Spec.Rotate = -1 },
		"another kind's envelope": func(c *OIDCClient) { c.TypeMeta = typeMetaFor(KindOIDCProvider) },
	} {
		require.Equal(t, fault.Invalid, fault.KindOf(oidcClient(mutate).Validate()), why)
	}
	require.Equal(t, ObjectName("notes"), oidcClient(nil).ClientSecretName())
	require.Equal(t, ObjectName("mine"), oidcClient(func(c *OIDCClient) { c.Spec.CredentialSecretName = "mine" }).ClientSecretName())
}

// ADR-0376 Decision 3: client belongs to the oidc stance, as a DNS label, on a Route, a rule, an ingress.auth and a
// Namespace's edgeDefaults.auth.
func TestOIDCStanceClientValidate(t *testing.T) {
	t.Parallel()
	route := func(auth *RouteAuth) *Route {
		r := &Route{TypeMeta: typeMetaFor(KindRoute)}
		r.Name, r.Namespace, r.ResourceGroup = "notes", "staging", "rg1"
		r.Spec = RouteSpec{Host: "notes.example.com", Auth: auth, Rules: []RouteRule{{Path: "/", Backend: RouteBackend{Function: "app"}}}}
		return r
	}
	require.NoError(t, route(&RouteAuth{Mode: AuthOIDC, Provider: "sso", Client: "notes"}).Validate())
	for why, auth := range map[string]*RouteAuth{
		"a client with open":          {Mode: AuthOpen, Client: "notes"},
		"a client with authenticated": {Mode: AuthAuthenticated, Client: "notes"},
		"a client with no mode":       {Client: "notes"},
		"a client with no provider":   {Mode: AuthOIDC, Client: "notes"},
		"a bad client":                {Mode: AuthOIDC, Provider: "sso", Client: "Not_A_Label"},
	} {
		require.Equal(t, fault.Invalid, fault.KindOf(route(auth).Validate()), why)
	}
	rule := route(nil)
	rule.Spec.Rules[0].Auth = &RouteAuth{Mode: AuthOpen, Client: "notes"}
	require.Equal(t, fault.Invalid, fault.KindOf(rule.Validate()), "a rule's client with open")

	fn := &Function{TypeMeta: typeMetaFor(KindFunction)}
	fn.Name, fn.Namespace, fn.ResourceGroup = "app", "staging", "rg1"
	fn.Spec.Runtime, fn.Spec.Handler, fn.Spec.Image = "nodejs22", "handle", "file:///tmp/x"
	fn.Spec.Ingress = &Ingress{Auth: &RouteAuth{Mode: AuthOpen, Client: "notes"}}
	require.Equal(t, fault.Invalid, fault.KindOf(fn.Validate()), "an ingress.auth client with open")

	n := &Namespace{TypeMeta: typeMetaFor(KindNamespace)}
	n.Name = "staging"
	n.Spec.EdgeDefaults = &EdgeDefaults{Auth: &EdgeAuth{Mode: AuthOIDC, Provider: "sso", Client: "notes"}}
	require.NoError(t, n.Validate())
	require.Equal(t, ObjectName("notes"), n.Spec.EdgeDefaults.Auth.RouteAuth().Client, "the Namespace's stance keeps its client")
	n.Spec.EdgeDefaults.Auth = &EdgeAuth{Mode: AuthOpen, Client: "notes"}
	require.Equal(t, fault.Invalid, fault.KindOf(n.Validate()), "an edgeDefaults.auth client with open")
}

// ADR-0376 Decision 2: the App's oidcClients section declares an OIDCClient or refers to one, as every section.
func TestAppOIDCClientsSection(t *testing.T) {
	t.Parallel()
	a := &App{TypeMeta: typeMetaFor(KindApp)}
	a.Name, a.Namespace, a.ResourceGroup = "notes", "staging", "rg1"
	a.Spec.OIDCClients = []AppOIDCClient{{Name: "notes", OIDCClientSpec: OIDCClientSpec{Provider: "sso", DisplayName: "Notes"}}, {Ref: "shared"}}
	require.NoError(t, a.Validate())
	parts := a.Parts()
	require.Len(t, parts, 1, "a ref entry is no part")
	c, ok := parts[0].(*OIDCClient)
	require.True(t, ok)
	require.Equal(t, ObjectName("notes"), c.Name)
	require.Equal(t, NamespaceName("staging"), c.Namespace)
	require.Equal(t, ResourceGroupName("rg1"), c.ResourceGroup)
	require.Equal(t, OIDCClientSpec{Provider: "sso", DisplayName: "Notes"}, c.Spec)
	require.Equal(t, []ObjectRef{{Kind: KindOIDCClient, Namespace: "staging", Name: "shared"}}, a.Refs())

	b, err := json.Marshal(a.Spec.OIDCClients)
	require.NoError(t, err)
	require.JSONEq(t, `[{"name":"notes","provider":"sso","displayName":"Notes"},{"ref":"shared"}]`, string(b))

	for why, entries := range map[string][]AppOIDCClient{
		"a ref with a field":  {{Ref: "shared", OIDCClientSpec: OIDCClientSpec{Provider: "sso"}}},
		"a repeated name":     {{Name: "notes", OIDCClientSpec: OIDCClientSpec{Provider: "sso"}}, {Name: "notes", OIDCClientSpec: OIDCClientSpec{Provider: "sso"}}},
		"no provider":         {{Name: "notes"}},
		"neither name or ref": {{OIDCClientSpec: OIDCClientSpec{Provider: "sso"}}},
	} {
		a.Spec.OIDCClients = entries
		err := a.Validate()
		require.Equal(t, fault.Invalid, fault.KindOf(err), why)
		require.ErrorContains(t, err, "spec.oidcClients[", why)
	}
}
