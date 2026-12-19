package router_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/edge/router"
)

// objects is a Getter over a fixed set of objects.
type objects map[v1.ObjectRef]v1.Object

func (o objects) Get(_ context.Context, gvk v1.GroupVersionKind, ns v1.NamespaceName, name v1.ObjectName) (v1.Object, error) {
	if obj, ok := o[v1.ObjectRef{Kind: gvk.Kind, Namespace: ns, Name: name}]; ok {
		return obj, nil
	}
	return nil, fault.NotFoundf("test", "%s %s/%s not found", gvk.Kind, ns, name)
}

// ADR-0335 Decision 10 and ADR-0376 Decision 3: an oidc stance whose provider is missing is ProviderNotFound, else one
// whose client is missing ClientNotFound and one whose client is another provider's ClientMismatch.
func TestStanceRefusal(t *testing.T) {
	t.Parallel()
	client := func(name, provider v1.ObjectName) *v1.OIDCClient {
		c := &v1.OIDCClient{}
		c.Namespace, c.Name, c.Spec.Provider = "staging", name, provider
		return c
	}
	st := objects{
		{Kind: v1.KindOIDCProvider, Namespace: "staging", Name: "sso"}: &v1.OIDCProvider{},
		{Kind: v1.KindOIDCClient, Namespace: "staging", Name: "notes"}: client("notes", "sso"),
		{Kind: v1.KindOIDCClient, Namespace: "staging", Name: "wiki"}:  client("wiki", "public"),
	}
	for _, tc := range []struct {
		stance *v1.RouteAuth
		reason string
	}{
		{nil, ""},
		{&v1.RouteAuth{Mode: v1.AuthOpen}, ""},
		{&v1.RouteAuth{Mode: v1.AuthOIDC, Provider: "sso"}, ""},
		{&v1.RouteAuth{Mode: v1.AuthOIDC, Provider: "sso", Client: "notes"}, ""},
		{&v1.RouteAuth{Mode: v1.AuthOIDC, Provider: "gone", Client: "notes"}, router.ReasonProviderNotFound},
		{&v1.RouteAuth{Mode: v1.AuthOIDC, Provider: "sso", Client: "ghost"}, router.ReasonClientNotFound},
		{&v1.RouteAuth{Mode: v1.AuthOIDC, Provider: "sso", Client: "wiki"}, router.ReasonClientMismatch},
	} {
		reason, message, err := router.StanceRefusal(context.Background(), st, "staging", tc.stance, "spec.auth")
		require.NoError(t, err)
		require.Equal(t, tc.reason, reason, "%+v", tc.stance)
		if reason != "" {
			require.Contains(t, message, "spec.auth.", "the message names the field")
		}
	}
}
