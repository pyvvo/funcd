package addon_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/auth"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/provider"
	"github.com/pyvvo/funcd/internal/services/addon"
	"github.com/pyvvo/funcd/internal/store"
	"github.com/pyvvo/funcd/internal/store/memory"
)

const schema = `{"type":"object","properties":{"issuer":{"type":"string"},"port":{"type":"integer"},` +
	`"tags":{"type":"array","items":{"type":"string"}}},"required":["issuer","port","tags"],"additionalProperties":false}`

// ADR-0332 Decision 4: each value is a literal, kept, or one ${{ }} expression over config, its string or, when it is
// no string, its JSON.
func TestRenderEnv(t *testing.T) {
	t.Parallel()
	docs := map[string]json.RawMessage{"config": json.RawMessage(`{"issuer":"https://login.example.com","port":8080,"tags":["a","b"]}`)}
	schemas := map[string]json.RawMessage{"config": json.RawMessage(schema)}
	env, err := addon.RenderEnv(map[string]string{
		"PUB_URL": "${{ config.issuer }}", "PORT": "${{ config.port }}", "TAGS": "${{ config.tags }}", "MODE": "prod",
		"URL": "${{ config.issuer + '/auth' }}",
	}, docs, schemas)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"PUB_URL": "https://login.example.com", "PORT": "8080", "TAGS": `["a","b"]`,
		"MODE": "prod", "URL": "https://login.example.com/auth"}, env)

	_, err = addon.RenderEnv(map[string]string{"X": "${{ config.realm }}"}, docs, schemas)
	require.Equal(t, fault.Invalid, fault.KindOf(err), "a property the schema lacks")
}

// ADR-0332 Decision 4: at apply, a value that holds an expression must be one ${{ }} expression that the schema types.
func TestCheckEnv(t *testing.T) {
	t.Parallel()
	require.NoError(t, addon.CheckEnv(map[string]string{"A": "${{ config.issuer }}", "B": "literal"}, json.RawMessage(schema)))
	for name, env := range map[string]map[string]string{
		"a property the schema lacks": {"A": "${{ config.adminEmail }}"},
		"text around the expression":  {"A": "x${{ config.issuer }}"},
		"another document":            {"A": "${{ input.x }}"},
	} {
		require.Error(t, addon.CheckEnv(env, json.RawMessage(schema)), name)
	}
	require.Error(t, addon.CheckEnv(map[string]string{"A": "${{ config.issuer }}"}, nil), "no schema types no property")
	require.NoError(t, addon.CheckEnv(map[string]string{"A": "x"}, nil), "a literal needs no schema")
}

// noRuntime runs no engine; the mappings below never converge.
type noRuntime struct{}

func (noRuntime) Converge(context.Context, provider.ProviderSpec) (provider.ProviderStatus, error) {
	return provider.ProviderStatus{}, fault.Internalf("noRuntime", "no engine")
}
func (noRuntime) Teardown(context.Context, provider.ProviderRef) error { return nil }

// ADR-0332 Decisions 2 and 4: an Addon's change reaches every object of its kind, in every namespace, whatever the
// Addon's name; a Secret's change reaches the objects of its namespace that bind it.
func TestMapAddonAndSecret(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := store.New(memory.New())
	t.Cleanup(func() { _ = st.Close() })
	seed := func(ns v1.NamespaceName, name v1.ObjectName, kind string, secrets ...v1.ObjectName) {
		o := &v1.AddonObject{TypeMeta: v1.TypeMeta{APIVersion: "funcd.io/v1alpha1", Kind: v1.KindAddonObject}}
		o.Name, o.Namespace, o.ResourceGroup = name, ns, "rg1"
		o.Spec.Kind, o.Spec.Bindings.Secret = kind, secrets
		_, err := st.Create(ctx, o)
		require.NoError(t, err)
	}
	seed("a", "login", "IdentityProvider", "keys")
	seed("b", "login", "IdentityProvider")
	seed("a", "echo", "EchoService", "keys")
	seed("a", "other", "EchoService", "other-keys")
	r, err := addon.NewReconciler(addon.Deps{Store: st, Provider: noRuntime{}})
	require.NoError(t, err)

	req := func(ns v1.NamespaceName, name v1.ObjectName) controller.Request {
		return controller.Request{GVK: v1.KindAddonObject.GVK(), Namespace: ns, Name: name}
	}
	idp := &v1.Addon{ObjectMeta: v1.ObjectMeta{Name: "any-name"}, Spec: v1.AddonSpec{Runtimes: []v1.ShippedRuntime{{Name: "identityprovider", Workloads: []v1.Workload{v1.WorkloadEngine},
		Attributes: &v1.AddonAttributes{Kind: "IdentityProvider"}}}}}
	require.ElementsMatch(t, []controller.Request{req("a", "login"), req("b", "login")}, r.MapAddon(ctx, idp))
	keys := &v1.Secret{ObjectMeta: v1.ObjectMeta{Name: "keys", Namespace: "a"}}
	require.ElementsMatch(t, []controller.Request{req("a", "login"), req("a", "echo")}, r.MapSecret(ctx, keys))
}

// ADR-0335 Decision 10: an OIDCProvider's change reaches the objects of its namespace whose own ingress.auth names it.
func TestMapOIDCProvider(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := store.New(memory.New())
	t.Cleanup(func() { _ = st.Close() })
	seed := func(ns v1.NamespaceName, name, provider v1.ObjectName) {
		o := &v1.AddonObject{TypeMeta: v1.TypeMeta{APIVersion: "funcd.io/v1alpha1", Kind: v1.KindAddonObject}}
		o.Name, o.Namespace, o.ResourceGroup, o.Spec.Kind = name, ns, "rg1", "IdentityProvider"
		o.Spec.Ingress = &v1.Ingress{Host: string(name) + ".example.com"}
		if provider != "" {
			o.Spec.Ingress.Auth = &v1.RouteAuth{Mode: v1.AuthOIDC, Provider: provider}
		}
		_, err := st.Create(ctx, o)
		require.NoError(t, err)
	}
	seed("a", "behind", "sso")
	seed("a", "other", "other-sso")
	seed("a", "open", "")
	seed("b", "elsewhere", "sso")
	r, err := addon.NewReconciler(addon.Deps{Store: st, Provider: noRuntime{}})
	require.NoError(t, err)

	sso := &v1.OIDCProvider{ObjectMeta: v1.ObjectMeta{Name: "sso", Namespace: "a"}}
	require.Equal(t, []controller.Request{{GVK: v1.KindAddonObject.GVK(), Namespace: "a", Name: "behind"}},
		r.MapOIDCProvider(ctx, sso))
}

// register stores a, then stamps its first revision as the Addon's reconciler does (ADR-0339 Decision 1), so an
// object of its kind has a revision to pin.
func register(t *testing.T, st store.Store, a *v1.Addon) {
	t.Helper()
	ctx := context.Background()
	_, err := st.Create(ctx, a)
	require.NoError(t, err)
	r, err := addon.NewReconciler(addon.Deps{Store: st, Provider: noRuntime{}})
	require.NoError(t, err)
	_, err = r.Revisions().Reconcile(ctx, controller.Request{GVK: v1.KindAddon.GVK(), Name: a.Name})
	require.NoError(t, err)
}

// stored is the object login of namespace a, of kind, as funcd stores it, and its Addon rauthy registering addonKind,
// with env; both are written to st directly, as no admission checks them.
func stored(t *testing.T, st store.Store, addonKind, kind string, env map[string]string) controller.Request {
	t.Helper()
	ctx := context.Background()
	a := &v1.Addon{TypeMeta: v1.TypeMeta{APIVersion: "funcd.io/v1alpha1", Kind: v1.KindAddon}}
	a.Name = "rauthy"
	a.Spec = v1.AddonSpec{Runtimes: []v1.ShippedRuntime{{Name: v1.RuntimeName(strings.ToLower(addonKind)), Image: "ghcr.io/pyvvo/funcd-rauthy@sha256:7686fef5edcb27399e23f8386fecb03b13f909966d2c3c4708095e2c31ccfe2d", Workloads: []v1.Workload{v1.WorkloadEngine},
		Attributes: &v1.AddonAttributes{Kind: addonKind, Port: 8080, Readiness: v1.AddonReadiness{Path: "/ping"}, Env: env}}}}
	register(t, st, a)
	o := &v1.AddonObject{TypeMeta: v1.TypeMeta{APIVersion: "funcd.io/v1alpha1", Kind: v1.KindAddonObject}}
	o.Name, o.Namespace, o.ResourceGroup, o.Spec.Kind = "login", "a", "rg1", kind
	_, err := st.Create(ctx, o)
	require.NoError(t, err)
	return controller.Request{GVK: v1.KindAddonObject.GVK(), Namespace: "a", Name: "login"}
}

// readyReason is the Ready reason of the stored object login of namespace a.
func readyReason(t *testing.T, st store.Store) string {
	t.Helper()
	obj, err := st.Get(context.Background(), v1.KindAddonObject.GVK(), "a", "login")
	require.NoError(t, err)
	c, _ := obj.(*v1.AddonObject).Status.Conditions.Get("Ready")
	return c.Reason
}

// ADR-0332 Decision 2: an object's Addon is the one whose kind has its plural, as the API finds it, so an Addon that
// registers the kind again in another case runs the objects stored under the first. A converge that fails is
// EngineConvergeFailed, as for a Lake.
func TestReconcileFindsTheAddonByPlural(t *testing.T) {
	t.Parallel()
	st := store.New(memory.New())
	t.Cleanup(func() { _ = st.Close() })
	req := stored(t, st, "Identityprovider", "IdentityProvider", nil)
	r, err := addon.NewReconciler(addon.Deps{Store: st, Provider: noRuntime{}, RunsImages: true})
	require.NoError(t, err)

	_, err = r.Reconcile(context.Background(), req)
	require.Error(t, err, "noRuntime's converge fails")
	require.Equal(t, "EngineConvergeFailed", readyReason(t, st), "the object found its Addon and converged")
	idp := &v1.Addon{ObjectMeta: v1.ObjectMeta{Name: "rauthy"}, Spec: v1.AddonSpec{Runtimes: []v1.ShippedRuntime{{Name: "identityprovider", Workloads: []v1.Workload{v1.WorkloadEngine},
		Attributes: &v1.AddonAttributes{Kind: "Identityprovider"}}}}}
	require.Equal(t, []controller.Request{req}, r.MapAddon(context.Background(), idp))
}

// ADR-0332 Decision 4: an env that does not render holds the object Pending, EnvInvalid, with no engine. The apply
// checks each env value, so this Addon is one written before a check that it now fails.
func TestReconcileHoldsAnObjectWhoseEnvFails(t *testing.T) {
	t.Parallel()
	st := store.New(memory.New())
	t.Cleanup(func() { _ = st.Close() })
	req := stored(t, st, "IdentityProvider", "IdentityProvider", map[string]string{"PUB_URL": "${{ config. }}"})
	r, err := addon.NewReconciler(addon.Deps{Store: st, Provider: noRuntime{}, RunsImages: true})
	require.NoError(t, err)

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "EnvInvalid", readyReason(t, st))
}

// unavailableRuntime can run no engine, as funcdctl dev's with no container engine (ADR-0334 Decision 1).
type unavailableRuntime struct{}

func (unavailableRuntime) Converge(context.Context, provider.ProviderSpec) (provider.ProviderStatus, error) {
	return provider.ProviderStatus{Reason: "RuntimeUnavailable"}, fault.Unavailablef("funcdctl dev", "no Docker engine answers, and nerdctl is not on PATH")
}
func (unavailableRuntime) Teardown(context.Context, provider.ProviderRef) error { return nil }

// ADR-0334 Decision 1: an object on a runtime that can run no engine waits Pending, RuntimeUnavailable, with the
// runtime's own words, and no retry: the runtime is chosen at dev's start.
func TestRuntimeUnavailableNamesWhy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := store.New(memory.New())
	t.Cleanup(func() { _ = st.Close() })
	a := &v1.Addon{TypeMeta: v1.TypeMeta{APIVersion: "funcd.io/v1alpha1", Kind: v1.KindAddon}}
	a.Name, a.Spec = "whoami", v1.AddonSpec{Runtimes: []v1.ShippedRuntime{{Name: "echoservice", Image: "traefik/whoami@sha256:" + strings.Repeat("a", 64), Workloads: []v1.Workload{v1.WorkloadEngine},
		Attributes: &v1.AddonAttributes{Kind: "EchoService", Port: 80, Readiness: v1.AddonReadiness{Path: "/health"}}}}}
	register(t, st, a)
	o := &v1.AddonObject{TypeMeta: v1.TypeMeta{APIVersion: "funcd.io/v1alpha1", Kind: v1.KindAddonObject}}
	o.Name, o.Namespace, o.ResourceGroup, o.Spec.Kind = "echo", "default", "rg1", "EchoService"
	_, err := st.Create(ctx, o)
	require.NoError(t, err)
	r, err := addon.NewReconciler(addon.Deps{Store: st, Provider: unavailableRuntime{}, RunsImages: true})
	require.NoError(t, err)

	res, err := r.Reconcile(ctx, controller.Request{GVK: v1.KindAddonObject.GVK(), Namespace: "default", Name: "echo"})
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter, "no retry")
	got, err := st.Get(ctx, v1.KindAddonObject.GVK(), "default", "echo")
	require.NoError(t, err)
	status := got.(*v1.AddonObject).Status
	require.Equal(t, v1.PhasePending, status.Phase)
	ready := status.Conditions[0]
	require.Equal(t, "RuntimeUnavailable", ready.Reason)
	require.Contains(t, ready.Message, "nerdctl is not on PATH")
}

// tokenSecrets answers env, or err, for any Secret.
type tokenSecrets struct {
	env map[string]string
	err error
}

func (s *tokenSecrets) ResolveEnv(context.Context, auth.Identity, v1.NamespaceName, []string) (map[string]string, error) {
	return s.env, s.err
}

// recordingRuntime runs any engine at once and keeps what it was asked.
type recordingRuntime struct {
	converged []provider.ProviderSpec
	tornDown  int
}

func (r *recordingRuntime) Converge(_ context.Context, s provider.ProviderSpec) (provider.ProviderStatus, error) {
	r.converged = append(r.converged, s)
	return provider.ProviderStatus{Running: 1, Ready: true, Address: "127.0.0.1:1"}, nil
}
func (r *recordingRuntime) Teardown(context.Context, provider.ProviderRef) error {
	r.tornDown++
	return nil
}

// ADR-0379 Decision 11: while a Store that an object binds cannot be read, an engine that runs keeps its environment and
// its supervision, and one that does not run waits, BindingResolveFailed: before its first start and after a restart,
// whatever the stored status says. Both come back by themselves, and a changed value, of the keys secretKeys lists, then
// replaces the engine. A forbidden read still stops it (ADR-0332 Decision 4).
func TestUnreadableStoreKeepsTheEngine(t *testing.T) {
	t.Parallel()
	st := store.New(memory.New())
	t.Cleanup(func() { _ = st.Close() })
	req := stored(t, st, "Tunnel", "Tunnel", nil)
	edit := func(kind v1.Kind, name v1.ObjectName, ns v1.NamespaceName, change func(v1.Object)) {
		obj, err := st.Get(t.Context(), kind.GVK(), ns, name)
		require.NoError(t, err)
		change(obj)
		_, err = st.Update(t.Context(), obj)
		require.NoError(t, err)
	}
	edit(v1.KindAddonObject, "login", "a", func(o v1.Object) { o.(*v1.AddonObject).Spec.Bindings.Secret = []v1.ObjectName{"outputs"} })
	edit(v1.KindAddonRevision, v1.AddonRevisionName("rauthy", 1), "", func(o v1.Object) {
		o.(*v1.AddonRevision).Spec.Spec.Runtimes[0].Attributes.SecretKeys = []string{"FRP_TOKEN"}
	})
	down := fault.Unavailablef("test", "disk gone")
	secrets := &tokenSecrets{}
	var rt *recordingRuntime
	var r *addon.Reconciler
	start := func() {
		var err error
		rt = &recordingRuntime{}
		r, err = addon.NewReconciler(addon.Deps{Store: st, Provider: rt, RunsImages: true, Secrets: secrets, ReferentPollInterval: time.Second})
		require.NoError(t, err)
	}
	object := func() *v1.AddonObject {
		obj, err := st.Get(t.Context(), v1.KindAddonObject.GVK(), "a", "login")
		require.NoError(t, err)
		return obj.(*v1.AddonObject)
	}
	pass := func() time.Duration {
		res, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		return res.RequeueAfter
	}
	waits := func() {
		require.Equal(t, time.Second, pass(), "no event tells an object that its Store is readable")
		require.Equal(t, "BindingResolveFailed", readyReason(t, st))
		require.Empty(t, object().Status.Address)
		require.Empty(t, rt.converged, "no engine starts without its Store")
	}

	start()
	secrets.err = down
	waits()

	secrets.err, secrets.env = nil, map[string]string{"FRP_TOKEN": "t1", "OTHER": "x"}
	pass()
	require.Empty(t, readyReason(t, st), "Ready")
	require.Equal(t, "t1", rt.converged[0].Env["FRP_TOKEN"])
	require.NotContains(t, rt.converged[0].Env, "OTHER")
	torn := rt.tornDown
	secrets.err = down
	require.Equal(t, time.Second, pass())
	require.Empty(t, readyReason(t, st), "the engine that runs stays")
	require.Len(t, rt.converged, 2, "the pass converges, so an engine that died is started again")
	require.Equal(t, "t1", rt.converged[1].Env["FRP_TOKEN"], "with what it read")
	edit(v1.KindAddonObject, "login", "a", func(o v1.Object) { o.(*v1.AddonObject).Spec.Resources.Memory = "1Gi" })
	pass()
	require.Equal(t, object().Generation-1, object().Status.ObservedGeneration, "a spec whose bindings cannot be read is not observed yet")
	require.Equal(t, torn, rt.tornDown)

	start()
	waits()

	secrets.err, secrets.env = nil, map[string]string{"FRP_TOKEN": "t2"}
	pass()
	require.Equal(t, "t2", rt.converged[0].Env["FRP_TOKEN"])
	require.Equal(t, object().Generation, object().Status.ObservedGeneration)
	torn = rt.tornDown
	secrets.err = fault.Forbiddenf("test", "denied")
	pass()
	require.Equal(t, "BindingResolveFailed", readyReason(t, st))
	require.Greater(t, rt.tornDown, torn, "a forbidden read stops the engine")
	secrets.err = down
	pass()
	require.Equal(t, "BindingResolveFailed", readyReason(t, st))
	require.Len(t, rt.converged, 1, "a stopped engine keeps nothing")
}
