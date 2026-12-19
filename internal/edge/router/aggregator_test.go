package router_test

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/edge/router"
)

// recordingProgrammer records every snapshot it is Programmed with (a deep copy) and can be told to
// fail the next N calls. Safe for concurrent use — the aggregator serializes, but -race checks it.
type recordingProgrammer struct {
	mu        sync.Mutex
	snapshots [][]router.Entry
	failNext  int
	failErr   error
}

func (p *recordingProgrammer) Program(_ context.Context, entries []router.Entry, _ []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failNext > 0 {
		p.failNext--
		return p.failErr
	}
	cp := make([]router.Entry, len(entries))
	copy(cp, entries)
	p.snapshots = append(p.snapshots, cp)
	return nil
}

func (p *recordingProgrammer) last() []router.Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.snapshots) == 0 {
		return nil
	}
	return p.snapshots[len(p.snapshots)-1]
}

func (p *recordingProgrammer) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.snapshots)
}

func fnEntry(ns, fn, path string) router.Entry {
	return router.Entry{
		Namespace: v1.NamespaceName(ns),
		Rules:     []router.CompiledRule{{Path: path, Function: v1.ObjectName(fn)}},
		Owner:     router.Owner{Kind: v1.KindRoute, Namespace: v1.NamespaceName(ns), Name: v1.ObjectName(fn)},
	}
}

func upstreamEntry(ns, name, path, upstream string) router.Entry {
	return router.Entry{
		Namespace: v1.NamespaceName(ns),
		Auth:      v1.AuthOpen,
		Rules:     []router.CompiledRule{{Path: path, Upstream: upstream}},
		Owner:     router.Owner{Kind: v1.KindLake, Namespace: v1.NamespaceName(ns), Name: v1.ObjectName(name)},
	}
}

func set(t *testing.T, a *router.Aggregator, source string, entries ...router.Entry) []router.Verdict {
	t.Helper()
	v, err := a.Set(context.Background(), source, entries)
	require.NoError(t, err)
	return v
}

func countRules(entries []router.Entry) int {
	n := 0
	for _, e := range entries {
		n += len(e.Rules)
	}
	return n
}

// TestAggregator_RoutesCoexist covers scenario: routes-coexist — the user-Route source and the
// lake source are both present in the programmed union (the replace-all clobber is gone).
func TestAggregator_RoutesCoexist(t *testing.T) {
	t.Parallel()
	p := &recordingProgrammer{}
	a := router.NewAggregator(p, nil, nil, "", nil)

	set(t, a, "routes", fnEntry("default", "echo", "/echo"))
	set(t, a, "lake/default/lake", upstreamEntry("default", "lake", "/lake/lake", "http://127.0.0.1:9999"))

	require.Equal(t, 2, countRules(p.last()), "both sources coexist in the union — no clobber")
}

// TestAggregator_SourceIsolation covers scenario: aggregator-source-isolation — re-Setting the routes
// source leaves the lake source's entry intact.
func TestAggregator_SourceIsolation(t *testing.T) {
	t.Parallel()
	p := &recordingProgrammer{}
	a := router.NewAggregator(p, nil, nil, "", nil)

	set(t, a, "routes", fnEntry("default", "echo", "/echo"))
	set(t, a, "lake/default/lake", upstreamEntry("default", "lake", "/lake/lake", "http://up"))
	// the Route reconciler re-evaluates (a new Route) and re-Sets its whole slice.
	set(t, a, "routes", fnEntry("default", "echo", "/echo"), fnEntry("default", "api", "/api"))

	require.Equal(t, 3, countRules(p.last()), "the lake entry SURVIVES a routes re-Set — its partition is untouched")
}

// TestAggregator_Remove covers scenario: aggregator-remove — Set(nil) drops exactly that source.
func TestAggregator_Remove(t *testing.T) {
	t.Parallel()
	p := &recordingProgrammer{}
	a := router.NewAggregator(p, nil, nil, "", nil)

	set(t, a, "routes", fnEntry("default", "echo", "/echo"))
	set(t, a, "lake/default/lake", upstreamEntry("default", "lake", "/lake/lake", "http://up"))
	set(t, a, "lake/default/lake") // teardown

	require.Equal(t, 1, countRules(p.last()), "only the lake source's entry is removed")

	// removing an unknown source is a harmless no-op that re-programs the same table.
	set(t, a, "lake/never/existed")
	require.Equal(t, 1, countRules(p.last()))
}

// TestAggregator_ConcurrentSafe covers scenario: aggregator-concurrent-safe — many sources Setting
// concurrently never program a torn snapshot; the final table is the full union. Run with -race.
func TestAggregator_ConcurrentSafe(t *testing.T) {
	t.Parallel()
	p := &recordingProgrammer{}
	a := router.NewAggregator(p, nil, nil, "", nil)

	set(t, a, "routes")
	const n = 32
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			src := fmt.Sprintf("lake/ns/c%02d", i)
			_, err := a.Set(context.Background(), src, []router.Entry{upstreamEntry("ns", fmt.Sprintf("c%02d", i), fmt.Sprintf("/c%02d", i), "http://up")})
			require.NoError(t, err)
		}(i)
	}
	wg.Wait()

	require.Equal(t, n, countRules(p.last()), "the final union has every source's entry")
}

// TestAggregator_ProgramFailureAtomic covers scenario: aggregator-program-failure-atomic — a failed
// Program leaves the source map committed, so the next Set re-programs the FULL union.
func TestAggregator_ProgramFailureAtomic(t *testing.T) {
	t.Parallel()
	p := &recordingProgrammer{failNext: 1, failErr: fmt.Errorf("router down")}
	a := router.NewAggregator(p, nil, nil, "", nil)
	ctx := context.Background()

	_, err := a.Set(ctx, "routes", []router.Entry{fnEntry("default", "echo", "/echo")})
	require.Error(t, err, "the program error is surfaced so the reconciler retries")
	require.Equal(t, 0, p.calls(), "nothing was programmed on the failed call")

	// a subsequent Set from ANOTHER source re-programs the full union — the earlier source heals.
	set(t, a, "lake/default/lake", upstreamEntry("default", "lake", "/lake/lake", "http://up"))
	require.Equal(t, 2, countRules(p.last()), "the failed source's entry is re-programmed by the next Set (self-healing)")
}

// TestAggregator_Deterministic covers the no-flap property — identical desired state programs an
// identical table (entries in (namespace, name, kind rank) order), so re-reconciling doesn't churn.
func TestAggregator_Deterministic(t *testing.T) {
	t.Parallel()
	p := &recordingProgrammer{}
	a := router.NewAggregator(p, nil, nil, "", nil)

	set(t, a, "lake/default/lake", upstreamEntry("default", "lake", "/lake/lake", "http://up"))
	set(t, a, "routes", fnEntry("default", "echo", "/echo"))
	first := p.last()
	// re-Set both with identical content; the union must be byte-identical order (sorted keys).
	set(t, a, "routes", fnEntry("default", "echo", "/echo"))
	second := p.last()
	require.Equal(t, first, second, "identical desired state ⇒ identical union (no flap)")
	require.Equal(t, v1.ObjectName("echo"), first[0].Owner.Name, "entries are ordered by owner (namespace, name), not by source key")
}

// TestAggregator_EmptySourceRejected confirms an empty source key is rejected (a wiring-bug guard).
func TestAggregator_EmptySourceRejected(t *testing.T) {
	t.Parallel()
	a := router.NewAggregator(&recordingProgrammer{}, nil, nil, "", nil)
	_, err := a.Set(context.Background(), "", []router.Entry{fnEntry("default", "echo", "/echo")})
	require.Error(t, err)
}

// TestRouter_ResolvesUpstream covers the Upstream backend threading through compile → Resolve: an
// Internal (Upstream) entry resolves to a Match carrying the upstream + stripped prefix.
func TestRouter_ResolvesUpstream(t *testing.T) {
	t.Parallel()
	rtr := router.New()
	require.NoError(t, rtr.Program(context.Background(), []router.Entry{
		upstreamEntry("default", "lake", "/lake/lake", "http://10.63.0.1:34517"),
	}, nil))
	m, ok := rtr.Resolve("any", "/lake/lake/db", "POST")
	require.True(t, ok, "the upstream entry matches its prefix subtree")
	require.Equal(t, "http://10.63.0.1:34517", m.Upstream, "the match carries the node-private upstream")
	require.Empty(t, m.Function, "an upstream backend has no Function")
	require.Equal(t, "/lake/lake", m.StripPrefix, "the matched prefix is stripped to address the upstream at its root")
}

func withHost(e router.Entry, host string) router.Entry {
	e.Host = host
	return e
}

// modesOf is a ModeFunc over a fixed table; a namespace outside it is NotFound (implicit).
func modesOf(m map[v1.NamespaceName]v1.ExposureMode) router.DefaultsFunc {
	return func(_ context.Context, ns v1.NamespaceName) (router.NamespaceDefaults, error) {
		if mode, ok := m[ns]; ok {
			return router.NamespaceDefaults{Mode: mode}, nil
		}
		return router.NamespaceDefaults{}, fault.NotFoundf("test", "namespace %q", ns)
	}
}

// notified records the owners the aggregator asks to re-run.
type notified struct {
	mu     sync.Mutex
	owners []router.Owner
}

func (n *notified) notify(o router.Owner) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.owners = append(n.owners, o)
}

func (n *notified) take() []router.Owner {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := n.owners
	n.owners = nil
	return out
}

// TestAggregator_ValidatesBeforeCommit: an entry without a ranked owner, or with an owner in another namespace,
// and a ModeFunc error each fail the Set with nothing committed or programmed.
func TestAggregator_ValidatesBeforeCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := &recordingProgrammer{}
	var modeErr error
	a := router.NewAggregator(p, func(context.Context, v1.NamespaceName) (router.NamespaceDefaults, error) {
		return router.NamespaceDefaults{Mode: v1.ExposureImplicit}, modeErr
	}, nil, "", nil)
	set(t, a, "routes", fnEntry("default", "echo", "/echo"))
	calls := p.calls()

	unranked := fnEntry("default", "x", "/x")
	unranked.Owner.Kind = v1.KindFunction
	otherNS := fnEntry("default", "y", "/y")
	otherNS.Owner.Namespace = "other"
	noOwner := fnEntry("default", "z", "/z")
	noOwner.Owner = router.Owner{}
	for _, bad := range []router.Entry{unranked, otherNS, noOwner} {
		_, err := a.Set(ctx, "routes", []router.Entry{bad})
		require.Error(t, err)
		require.Equal(t, fault.Invalid, fault.KindOf(err))
	}
	require.Equal(t, calls, p.calls(), "a refused Set programs nothing")

	modeErr = fault.Unavailablef("test", "store down")
	_, err := a.Set(ctx, "routes", []router.Entry{fnEntry("default", "hostless", "/h")})
	require.Error(t, err)
	require.Equal(t, calls, p.calls(), "a ModeFunc error programs nothing")

	modeErr = nil
	set(t, a, "lake/default/lake", withHost(upstreamEntry("default", "lake", "/lake/lake", "http://up"), "lake.example"))
	require.Equal(t, 2, countRules(p.last()), "the refused Sets left the routes source as it was")
}

// TestScenario_same_name_tie_route_first covers scenario: same-name-tie-route-first — Route a/x and
// Lake a/x on one claim: the Route wins whatever the Set order, and the lake reports RouteConflict.
func TestScenario_same_name_tie_route_first(t *testing.T) {
	t.Parallel()
	rtr := router.New()
	n := &notified{}
	a := router.NewAggregator(rtr, nil, n.notify, "", nil)
	cat := withHost(upstreamEntry("a", "x", "/q", "http://cat"), "h")
	rt := withHost(fnEntry("a", "x", "/q"), "h")

	require.Equal(t, "EdgeStarting", set(t, a, "lake/a/x", cat)[0].Reason, "no lake entry before the Route table loads")
	require.Empty(t, set(t, a, "routes", rt)[0].Reason, "the Route is programmed")
	require.Equal(t, []router.Owner{cat.Owner}, n.take(), "the lake's verdict changed, so it is re-run")

	v := set(t, a, "lake/a/x", cat)[0]
	require.Equal(t, "RouteConflict", v.Reason)
	require.Contains(t, v.Message, "Route a/x")
	m, ok := rtr.Resolve("h", "/q", "GET")
	require.True(t, ok)
	require.Equal(t, v1.ObjectName("x"), m.Function, "the Route serves the claim")
	require.Empty(t, m.Upstream)
}

// TestScenario_reserved_prefix_refused covers scenario: reserved-prefix-refused — a claim of default's that stays
// host-less, under /function/ (any source, any mode, any spelling of the path), and a host-less lake at / are
// refused; with no host-less / Route, nothing in the edge table matches /function/f, so the data plane serves it by
// name. A non-default namespace's host-less claim is on its namespace host, where /function/ is its own (ADR-0240).
func TestScenario_reserved_prefix_refused(t *testing.T) {
	t.Parallel()
	for _, mode := range []v1.ExposureMode{v1.ExposureImplicit, v1.ExposureExplicit} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			rtr := router.New()
			a := router.NewAggregator(rtr, modesOf(map[v1.NamespaceName]v1.ExposureMode{"default": mode}), nil, "", nil)

			v := set(t, a, "routes", fnEntry("default", "rf", "/function/f"), withHost(fnEntry("default", "rh", "/function/g"), "h"),
				fnEntry("im", "rn", "/function/n"))
			require.Equal(t, "ReservedPath", v[0].Reason, "a host-less Route of default under /function/ is refused")
			require.Empty(t, v[1].Reason, "with a host it is allowed")
			require.Empty(t, v[2].Reason, "im's claim is on im.localhost")

			for i, p := range []string{"/function/f", "/function", "/function/", "//function/f", "/"} {
				name := fmt.Sprintf("c%d", i)
				v := set(t, a, "lake/default/"+name, upstreamEntry("default", name, p, "http://up"))
				require.Equal(t, "ReservedPath", v[0].Reason, "host-less lake at %q", p)
			}
			require.Empty(t, set(t, a, "lake/default/root", withHost(upstreamEntry("default", "root", "/", "http://up"), "h"))[0].Reason,
				"a lake at / with a host is allowed")

			_, ok := rtr.Resolve("any", "/function/f", "POST")
			require.False(t, ok, "no edge row matches, so POST /function/f reaches Function f by name")
		})
	}
}

// TestScenario_lake_vs_lake_handover covers scenario: lake-vs-lake-handover — when the winning
// lake is deleted, the loser's entry is programmed and its reconciler is re-run with no change to it.
func TestScenario_lake_vs_lake_handover(t *testing.T) {
	t.Parallel()
	rtr := router.New()
	n := &notified{}
	a := router.NewAggregator(rtr, nil, n.notify, "", nil)
	set(t, a, "routes")
	ca := withHost(upstreamEntry("a", "c", "/q", "http://a"), "h")
	cb := withHost(upstreamEntry("b", "c", "/q", "http://b"), "h")

	require.Empty(t, set(t, a, "lake/a/c", ca)[0].Reason)
	v := set(t, a, "lake/b/c", cb)[0]
	require.Equal(t, "RouteConflict", v.Reason)
	require.Contains(t, v.Message, "Lake a/c")
	n.take()

	set(t, a, "lake/a/c")
	require.Equal(t, []router.Owner{cb.Owner}, n.take(), "b/c is re-run without another change to it")
	m, ok := rtr.Resolve("h", "/q", "GET")
	require.True(t, ok)
	require.Equal(t, "http://b", m.Upstream, "b/c's entry is programmed")
	require.Empty(t, set(t, a, "lake/b/c", cb)[0].Reason, "the re-run reports IngressReady=True")
}

// restartClaims are the claims of the ADR-0176 scenarios, one namespace pair per scenario.
func restartClaims() map[string][]router.Entry {
	src := map[string][]router.Entry{"routes": {
		withHost(fnEntry("a1", "r", "/q"), "h1"),
		withHost(fnEntry("b2", "r", "/q"), "h2"),
		withHost(fnEntry("a3", "x", "/q"), "h3"),
		fnEntry("default", "rf", "/function/f"),
	}}
	for _, e := range []router.Entry{
		withHost(upstreamEntry("b1", "c", "/q", "http://b1"), "h1"),
		withHost(upstreamEntry("a2", "c", "/q", "http://a2"), "h2"),
		withHost(upstreamEntry("a3", "x", "/q", "http://a3"), "h3"),
		withHost(upstreamEntry("a4", "c", "/q", "http://a4"), "h4"),
		withHost(upstreamEntry("b4", "c", "/q", "http://b4"), "h4"),
		upstreamEntry("default", "c", "/q", "http://ex"),
		upstreamEntry("default", "cf", "/function/f", "http://cf"),
		upstreamEntry("default", "root", "/", "http://root"),
	} {
		src["lake/"+string(e.Owner.Namespace)+"/"+string(e.Owner.Name)] = []router.Entry{e}
	}
	return src
}

// boot Sets every source in order, checking that no lake entry is programmed before "routes" has Set, then
// re-runs every source once, as NotifyFunc would, and returns the settled verdicts and the programmed table.
func boot(t *testing.T, claims map[string][]router.Entry, order []string) (map[router.Owner]router.Verdict, []router.Entry) {
	t.Helper()
	p := &recordingProgrammer{}
	n := &notified{}
	a := router.NewAggregator(p, modesOf(map[v1.NamespaceName]v1.ExposureMode{"default": v1.ExposureExplicit}), n.notify, "", nil)
	routesSet, held := false, false
	for _, src := range order {
		v := set(t, a, src, claims[src]...)
		if src == "routes" {
			routesSet = true
			if held {
				require.NotEmpty(t, n.take(), "the held lakes are re-run once the Route table loads")
			}
			continue
		}
		held = held || !routesSet
		if !routesSet {
			require.Contains(t, []string{"EdgeStarting", "HostRequired", "ReservedPath"}, v[0].Reason)
			for _, e := range p.last() {
				require.NotEqual(t, v1.KindLake, e.Owner.Kind, "no lake entry is programmed before the Route table loads")
			}
		}
	}
	got := map[router.Owner]router.Verdict{}
	for _, src := range order {
		for _, v := range set(t, a, src, claims[src]...) {
			got[v.Owner] = v
		}
	}
	return got, p.last()
}

// TestScenario_verdict_restart_stable covers scenario: verdict-restart-stable — the sources Set in the reverse
// order after a restart reach the same verdicts and the same programmed table.
func TestScenario_verdict_restart_stable(t *testing.T) {
	t.Parallel()
	claims := restartClaims()
	order := make([]string, 0, len(claims))
	order = append(order, "routes")
	for src := range claims {
		if src != "routes" {
			order = append(order, src)
		}
	}
	sort.Strings(order[1:])
	before, beforeTable := boot(t, claims, order)

	reversed := make([]string, len(order))
	for i, src := range order {
		reversed[len(order)-1-i] = src
	}
	after, afterTable := boot(t, claims, reversed)

	require.Equal(t, before, after, "every verdict is the same after the restart")
	require.Equal(t, beforeTable, afterTable, "the programmed table is the same after the restart")

	reason := func(kind v1.Kind, ns, name string) string {
		return before[router.Owner{Kind: kind, Namespace: v1.NamespaceName(ns), Name: v1.ObjectName(name)}].Reason
	}
	require.Empty(t, reason(v1.KindRoute, "a1", "r"))
	require.Equal(t, "RouteConflict", reason(v1.KindLake, "b1", "c"))
	require.Empty(t, reason(v1.KindLake, "a2", "c"))
	require.Equal(t, "RouteConflict", reason(v1.KindRoute, "b2", "r"))
	require.Empty(t, reason(v1.KindRoute, "a3", "x"))
	require.Equal(t, "RouteConflict", reason(v1.KindLake, "a3", "x"))
	require.Empty(t, reason(v1.KindLake, "a4", "c"))
	require.Equal(t, "RouteConflict", reason(v1.KindLake, "b4", "c"))
	require.Equal(t, "HostRequired", reason(v1.KindLake, "default", "c"))
	require.Equal(t, "ReservedPath", reason(v1.KindRoute, "default", "rf"))
	require.Equal(t, "ReservedPath", reason(v1.KindLake, "default", "cf"))
	require.Equal(t, "ReservedPath", reason(v1.KindLake, "default", "root"))
}

// "/api" and "/api/" Prefix claims serve the same subtree, so two namespaces claiming them conflict.
func TestIssue701_TrailingSlashPrefixClaimsSamePath(t *testing.T) {
	t.Parallel()
	rtr := router.New()
	a := router.NewAggregator(rtr, nil, nil, "", nil)

	v := set(t, a, "routes", withHost(fnEntry("a", "x", "/api"), "h"), withHost(fnEntry("b", "y", "/api/"), "h"))
	require.Empty(t, v[0].Reason, "a/x wins the lexical tie-break")
	require.Equal(t, "RouteConflict", v[1].Reason, "/api/ claims the same subtree as /api")
	m, ok := rtr.Resolve("h", "/api/users", "GET")
	require.True(t, ok)
	require.Equal(t, v1.ObjectName("x"), m.Function)
}

// TestAggregator_HostSpellingsAreOneClaim: a host written with a port, in another letter case or with a trailing
// dot is the same claim as its plain spelling, so another namespace cannot take the host by respelling it.
func TestAggregator_HostSpellingsAreOneClaim(t *testing.T) {
	t.Parallel()
	for _, spelling := range []string{"shop.test:8081", "SHOP.TEST", "shop.test."} {
		t.Run(spelling, func(t *testing.T) {
			t.Parallel()
			rtr := router.New()
			a := router.NewAggregator(rtr, modesOf(map[v1.NamespaceName]v1.ExposureMode{"a": v1.ExposureExplicit, "b": v1.ExposureExplicit}), nil, "", nil)

			v := set(t, a, "routes", withHost(fnEntry("a", "shop", "/"), "shop.test"), withHost(fnEntry("b", "evil", "/"), spelling))
			require.Empty(t, v[0].Reason, "the owner keeps its claim")
			require.Equal(t, "RouteConflict", v[1].Reason, "%q is the owner's host in another spelling", spelling)
			require.Equal(t, []string{"shop.test"}, rtr.Hosts())
		})
	}
}

// An add-on object's entry takes the rank after the Lake's (ADR-0332 Decision 5): on a same-name tie for one claim, the
// Lake keeps it and the add-on object reports RouteConflict, and the claim it holds alone keeps its path rules.
func TestAggregator_AddonObjectRankedAfterTheLake(t *testing.T) {
	t.Parallel()
	rtr := router.New()
	a := router.NewAggregator(rtr, nil, nil, "", nil)
	set(t, a, "routes")
	lake := withHost(upstreamEntry("a", "x", "/q", "http://lake"), "h")
	addon := withHost(upstreamEntry("a", "x", "/q", "http://engine"), "h")
	addon.Owner.Kind = v1.KindAddonObject
	addon.Rules[0].KeepPath, addon.Rules[0].PrivatePaths = true, []string{"/q/private"}

	require.Empty(t, set(t, a, "lake/a/x", lake)[0].Reason)
	v := set(t, a, "addon/a/x", addon)[0]
	require.Equal(t, "RouteConflict", v.Reason)
	require.Contains(t, v.Message, "Lake a/x")

	set(t, a, "lake/a/x")
	require.Empty(t, set(t, a, "addon/a/x", addon)[0].Reason)
	m, ok := rtr.Resolve("h", "/q/ping", "GET")
	require.True(t, ok)
	require.Equal(t, "http://engine", m.Upstream)
	require.True(t, m.KeepPath)
	require.Equal(t, []string{"/q/private"}, m.PrivatePaths)
}

// oidcEntry is a Route entry of ns on host whose stance signs callers in with provider.
func oidcEntry(ns v1.NamespaceName, name, host, path string, provider v1.ObjectName) router.Entry {
	return router.Entry{Namespace: ns, Host: host, Auth: v1.AuthOIDC, OIDC: &router.OIDCAuth{Provider: provider},
		Rules: []router.CompiledRule{{Path: path, Function: "fn"}}, Owner: router.Owner{Kind: v1.KindRoute, Namespace: ns, Name: v1.ObjectName(name)}}
}

// ADR-0335 Decisions 3 and 10: a host's entries name one provider; a later one naming another, or one naming two, is
// ProviderConflict after RouteConflict, and keeps its claims refused, so its paths answer 503 and no other rule takes them.
func TestAggregator_ProviderConflictKeepsItsClaims(t *testing.T) {
	t.Parallel()
	rtr := router.New()
	a := router.NewAggregator(rtr, nil, nil, "", nil)
	two := oidcEntry("staging", "two", "app.example.com", "/c", "sso")
	two.Rules = append(two.Rules, router.CompiledRule{Path: "/d", Function: "fn", Auth: v1.AuthOIDC, OIDC: &router.OIDCAuth{Provider: "other"}})
	verdicts := set(t, a, "routes",
		oidcEntry("staging", "app", "app.example.com", "/", "sso"),
		oidcEntry("staging", "zz", "app.example.com", "/b", "public"),
		oidcEntry("staging", "same", "app.example.com", "/s", "sso"),
		oidcEntry("staging", "b", "b.example.com", "/", "public"),
		oidcEntry("staging", "clash", "app.example.com", "/", "public"),
		two,
	)
	got := map[v1.ObjectName]string{}
	for _, v := range verdicts {
		got[v.Owner.Name] = v.Reason
	}
	require.Equal(t, map[v1.ObjectName]string{"app": "", "zz": router.ReasonProviderConflict, "same": "", "b": "",
		"clash": "RouteConflict", "two": router.ReasonProviderConflict}, got)
	m, ok := rtr.Resolve("app.example.com", "/b/x", "GET")
	require.True(t, ok)
	require.Equal(t, router.ReasonProviderConflict, m.Refused, "zz keeps /b")
	m, _ = rtr.Resolve("app.example.com", "/x", "GET")
	require.Empty(t, m.Refused)
	require.Equal(t, &router.OIDCAuth{Provider: "sso"}, m.OIDC)
}

// scenario: oidc-inherited-provider
// ADR-0335 Decision 3 (amended 2026-11-21): a rule with no stance uses its namespace's provider, so a later entry of
// its host naming another is ProviderConflict; an upstream row never inherits, so its host keeps another provider.
func TestScenarioOidcInheritedProvider(t *testing.T) {
	t.Parallel()
	rtr := router.New()
	a := router.NewAggregator(rtr, func(context.Context, v1.NamespaceName) (router.NamespaceDefaults, error) {
		return router.NamespaceDefaults{Mode: v1.ExposureImplicit, OIDC: &router.OIDCAuth{Provider: "sso"}}, nil
	}, nil, "", nil)
	shop := router.Entry{Namespace: "staging", Host: "shop.example.com", Rules: []router.CompiledRule{{Path: "/", Function: "fn"}},
		Owner: router.Owner{Kind: v1.KindRoute, Namespace: "staging", Name: "shop"}}
	got := map[v1.ObjectName]string{}
	for _, v := range set(t, a, "routes", shop, oidcEntry("staging", "zz", "shop.example.com", "/b", "public"),
		oidcEntry("staging", "zy", "lake.example.com", "/b", "public")) {
		got[v.Owner.Name] = v.Reason
	}
	lake := upstreamEntry("staging", "lake", "/", "http://up")
	lake.Auth, lake.Host = "", "lake.example.com"
	for _, v := range set(t, a, "lake/staging/lake", lake) {
		got[v.Owner.Name] = v.Reason
	}
	require.Equal(t, map[v1.ObjectName]string{"shop": "", "zz": router.ReasonProviderConflict, "zy": "", "lake": ""}, got)
	m, ok := rtr.Resolve("shop.example.com", "/b/x", "GET")
	require.True(t, ok)
	require.Equal(t, router.ReasonProviderConflict, m.Refused, "zz keeps /b and answers 503")
}

func clientEntry(name, host, path string, provider, client v1.ObjectName) router.Entry {
	e := oidcEntry("staging", name, host, path, provider)
	e.OIDC.Client = client
	return e
}

// ADR-0376 Decision 3: a host's entries use one client, the provider's own included; a later one using another, or one
// using two, is ClientConflict, after ProviderConflict, and keeps its claims refused, so its paths answer 503.
func TestAggregator_ClientConflictKeepsItsClaims(t *testing.T) {
	t.Parallel()
	rtr := router.New()
	a := router.NewAggregator(rtr, nil, nil, "", nil)
	two := clientEntry("two", "notes.example.com", "/c", "sso", "notes")
	two.Rules = append(two.Rules, router.CompiledRule{Path: "/d", Function: "fn", Auth: v1.AuthOIDC,
		OIDC: &router.OIDCAuth{Provider: "sso", Client: "other"}})
	both := clientEntry("both", "notes.example.com", "/e", "sso", "other")
	both.Rules = append(both.Rules, router.CompiledRule{Path: "/f", Function: "fn", Auth: v1.AuthOIDC, OIDC: &router.OIDCAuth{Provider: "public"}})
	got := map[v1.ObjectName]string{}
	for _, v := range set(t, a, "routes",
		clientEntry("notes", "notes.example.com", "/", "sso", "notes"),
		clientEntry("same", "notes.example.com", "/s", "sso", "notes"),
		clientEntry("zz", "notes.example.com", "/b", "sso", "other"),
		oidcEntry("staging", "own", "notes.example.com", "/o", "sso"),
		two,
		both,
		oidcEntry("staging", "www", "www.example.com", "/", "sso"),
		clientEntry("wwx", "www.example.com", "/x", "sso", "notes"),
	) {
		got[v.Owner.Name] = v.Reason
	}
	require.Equal(t, map[v1.ObjectName]string{"notes": "", "same": "", "zz": router.ReasonClientConflict,
		"own": router.ReasonClientConflict, "two": router.ReasonClientConflict, "both": router.ReasonProviderConflict,
		"www": "", "wwx": router.ReasonClientConflict}, got)
	m, ok := rtr.Resolve("notes.example.com", "/b/x", "GET")
	require.True(t, ok)
	require.Equal(t, router.ReasonClientConflict, m.Refused, "zz keeps /b")
	m, _ = rtr.Resolve("notes.example.com", "/x", "GET")
	require.Empty(t, m.Refused)
	require.Equal(t, &router.OIDCAuth{Provider: "sso", Client: "notes"}, m.OIDC, "the row carries the host's client")
}

// ADR-0376 Decision 3: a rule with no stance uses its namespace's client with its provider.
func TestAggregator_InheritedClientConflicts(t *testing.T) {
	t.Parallel()
	rtr := router.New()
	a := router.NewAggregator(rtr, func(context.Context, v1.NamespaceName) (router.NamespaceDefaults, error) {
		return router.NamespaceDefaults{Mode: v1.ExposureImplicit, OIDC: &router.OIDCAuth{Provider: "sso", Client: "notes"}}, nil
	}, nil, "", nil)
	shop := router.Entry{Namespace: "staging", Host: "shop.example.com", Rules: []router.CompiledRule{{Path: "/", Function: "fn"}},
		Owner: router.Owner{Kind: v1.KindRoute, Namespace: "staging", Name: "shop"}}
	got := map[v1.ObjectName]string{}
	for _, v := range set(t, a, "routes", shop, oidcEntry("staging", "zz", "shop.example.com", "/b", "sso"),
		clientEntry("same", "shop.example.com", "/s", "sso", "notes")) {
		got[v.Owner.Name] = v.Reason
	}
	require.Equal(t, map[v1.ObjectName]string{"shop": "", "zz": router.ReasonClientConflict, "same": ""}, got)
}
