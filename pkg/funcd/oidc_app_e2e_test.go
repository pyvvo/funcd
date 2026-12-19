//go:build e2e

package funcd_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/testkit/oidcprovider"
	"github.com/pyvvo/funcd/pkg/funcd"
	"github.com/pyvvo/funcd/pkg/sdk"
)

// The ADR-0376 scenarios that need the App controller and the owner collector: the App notes declares the OIDCClient
// notes and the Route notes on notes.example.com, which names it, and funcd registers the client at the in-test provider
// through the platform's back channel, its callbacks on https.

// appClientWithin is how long the App notes takes at most to register its client.
const appClientWithin = 15 * time.Second

const notesCallback = "https://notes.example.com/.auth/callback"

type appClientEnv struct {
	ctx context.Context
	c   *sdk.Client
	idp *oidcprovider.Provider
}

func startAppClient(t *testing.T) *appClientEnv {
	t.Helper()
	idp := oidcprovider.New(t, oidcprovider.Options{})
	p, err := funcd.New(funcd.InMemory(), funcd.WithOIDCBackChannel(idp.Transport()), funcd.WithEdgePublicScheme("https"),
		funcd.WithArtifactStore(shortDataDir(t)))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	c, err := sdk.New("http://"+p.Addr(), sdk.WithToken(funcd.DevToken))
	require.NoError(t, err)
	e := &appClientEnv{ctx: ctx, c: c, idp: idp}
	sso := &v1.OIDCProvider{TypeMeta: v1.TypeMeta{APIVersion: v1.KindOIDCProvider.GVK().APIVersion(), Kind: v1.KindOIDCProvider}}
	sso.Name, sso.Namespace, sso.ResourceGroup = "sso", "default", "rg1"
	sso.Spec = v1.OIDCProviderSpec{Issuer: idp.Issuer(), Client: v1.OIDCProviderClient{Registration: &v1.OIDCRegistration{}}}
	_, err = c.Apply(ctx, sso)
	require.NoError(t, err)
	return e
}

// notesApp is the App notes, its client shown as display.
func notesApp(display string) *v1.App {
	a := &v1.App{TypeMeta: v1.TypeMeta{APIVersion: v1.KindApp.GVK().APIVersion(), Kind: v1.KindApp}}
	a.Name, a.Namespace, a.ResourceGroup = "notes", "default", "rg1"
	a.Spec.Buckets = []v1.BucketEntry{{Name: "notes-web", Deletion: v1.DeletionDelete}}
	a.Spec.OIDCClients = []v1.AppOIDCClient{{Name: "notes", OIDCClientSpec: v1.OIDCClientSpec{Provider: "sso", DisplayName: display}}}
	a.Spec.Routes = []v1.AppRoute{{Name: "notes", RouteSpec: v1.RouteSpec{Host: "notes.example.com",
		Auth:  &v1.RouteAuth{Mode: v1.AuthOIDC, Provider: "sso", Client: "notes"},
		Rules: []v1.RouteRule{{Path: "/", Backend: v1.RouteBackend{Static: &v1.StaticBackend{Bucket: "notes-web"}}}}}}}
	return a
}

// registered waits until the OIDCClient notes is Ready and the provider holds its client under display, with the host's
// callback, and returns the client.
func (e *appClientEnv) registered(t *testing.T, display string) *v1.OIDCClient {
	t.Helper()
	var c *v1.OIDCClient
	require.Eventually(t, func() bool {
		obj, err := e.c.Get(e.ctx, v1.KindOIDCClient, "default", "notes")
		if err != nil {
			return false
		}
		c = obj.(*v1.OIDCClient)
		ready, _ := c.Status.Conditions.Get("Ready")
		got, ok := e.idp.Clients()[c.Status.ClientID]
		return ready.Status == v1.ConditionTrue && ok && got.Name == display
	}, appClientWithin, 50*time.Millisecond, "the OIDCClient notes registers as %q", display)
	require.Equal(t, []string{notesCallback}, e.idp.Clients()[c.Status.ClientID].RedirectURIs)
	return c
}

func (e *appClientEnv) gone(kind v1.Kind, name v1.ObjectName) bool {
	_, err := e.c.Get(e.ctx, kind, "default", name)
	return fault.KindOf(err) == fault.NotFound
}

// scenario: oidc-app-client-deleted
func TestScenarioOidcAppClientDeleted(t *testing.T) {
	t.Parallel()
	e := startAppClient(t)
	_, err := e.c.Apply(e.ctx, notesApp("Notes"))
	require.NoError(t, err)
	c := e.registered(t, "Notes")
	require.False(t, e.gone(v1.KindSecret, "notes"), "funcd wrote the client's Secret")
	require.Eventually(t, func() bool {
		obj, err := e.c.Get(e.ctx, v1.KindApp, "default", "notes")
		if err != nil {
			return false
		}
		return slices.Contains(obj.(*v1.App).Status.Children, v1.AppChild{Kind: v1.KindOIDCClient, Name: "notes", State: v1.AppChildReady})
	}, appClientWithin, 50*time.Millisecond, "the App's line of its client, which the live view draws, turns Ready")

	require.NoError(t, e.c.Delete(e.ctx, v1.KindApp, "default", "notes"))
	require.Eventually(t, func() bool { return e.gone(v1.KindOIDCClient, "notes") && e.gone(v1.KindSecret, "notes") },
		appClientWithin, 50*time.Millisecond, "app delete removes the OIDCClient and its Secret")
	_, kept := e.idp.Clients()[c.Status.ClientID]
	require.True(t, kept, "the client stays at the provider until its idle purge")
}

// scenario: oidc-client-display-name
func TestScenarioOidcClientDisplayName(t *testing.T) {
	t.Parallel()
	e := startAppClient(t)
	_, err := e.c.Apply(e.ctx, notesApp("Notes"))
	require.NoError(t, err)
	before := e.registered(t, "Notes")

	_, err = e.c.Apply(e.ctx, notesApp("Notes 2"))
	require.NoError(t, err)
	after := e.registered(t, "Notes 2")
	require.Equal(t, before.Status.ClientID, after.Status.ClientID, "the same client, renamed")
}
