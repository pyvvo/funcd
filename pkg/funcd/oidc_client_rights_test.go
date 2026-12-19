//go:build !e2e

package funcd_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/pkg/funcd"
	"github.com/pyvvo/funcd/pkg/sdk"
)

// scenario: oidc-client-rights
// ADR-0376 Decision 6: OIDCClient is a namespaced kind under the built-in RBAC, so a developer of staging writes one,
// directly or through an App, and a viewer reads it and gets 403 on a write: an App grants nothing its author lacks.
func TestScenarioOidcClientRights(t *testing.T) {
	t.Parallel()
	const admin, developer, viewer = "rights-admin", "rights-developer", "rights-viewer"
	p, err := funcd.New(funcd.InMemory(), funcd.WithCredentials(
		funcd.Credential{Token: admin, Role: "admin"},
		funcd.Credential{Token: developer, Role: "developer", Namespaces: []string{"staging"}},
		funcd.Credential{Token: viewer, Role: "viewer", Namespaces: []string{"staging"}},
	))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	as := func(token string) *sdk.Client {
		c, err := sdk.New("http://"+p.Addr(), sdk.WithToken(token))
		require.NoError(t, err)
		return c
	}
	ns := &v1.Namespace{TypeMeta: v1.TypeMeta{APIVersion: v1.KindNamespace.GVK().APIVersion(), Kind: v1.KindNamespace}}
	ns.Name = "staging"
	_, err = as(admin).Apply(ctx, ns)
	require.NoError(t, err)

	client := &v1.OIDCClient{TypeMeta: v1.TypeMeta{APIVersion: v1.KindOIDCClient.GVK().APIVersion(), Kind: v1.KindOIDCClient}}
	client.Name, client.Namespace, client.ResourceGroup = "notes", "staging", "rg1"
	client.Spec = v1.OIDCClientSpec{Provider: "sso", DisplayName: "Notes"}
	_, err = as(viewer).Apply(ctx, client)
	require.Equal(t, fault.Forbidden, fault.KindOf(err), "a viewer may not write an OIDCClient: %v", err)
	_, err = as(developer).Apply(ctx, client)
	require.NoError(t, err, "a developer of staging may")
	_, err = as(viewer).Get(ctx, v1.KindOIDCClient, "staging", "notes")
	require.NoError(t, err, "a viewer reads it")

	app := &v1.App{TypeMeta: v1.TypeMeta{APIVersion: v1.KindApp.GVK().APIVersion(), Kind: v1.KindApp}}
	app.Name, app.Namespace, app.ResourceGroup = "wiki", "staging", "rg1"
	app.Spec.OIDCClients = []v1.AppOIDCClient{{Name: "wiki", OIDCClientSpec: v1.OIDCClientSpec{Provider: "sso"}}}
	_, err = as(viewer).Apply(ctx, app)
	require.Equal(t, fault.Forbidden, fault.KindOf(err), "nor an App that declares one: %v", err)
	_, err = as(developer).Apply(ctx, app)
	require.NoError(t, err)
}
