package kv_test

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/auth"
	"github.com/pyvvo/funcd/internal/kvstore"
	kvbadger "github.com/pyvvo/funcd/internal/kvstore/badger"
	"github.com/pyvvo/funcd/internal/kvstore/memory"
	"github.com/pyvvo/funcd/internal/platform/clock"
	"github.com/pyvvo/funcd/internal/quota"
	"github.com/pyvvo/funcd/internal/services/kv"
)

// fakeResolver is a static BindingResolver: a map of (function, alias) → Binding, default-deny on a miss
// (ADR-0073 — the binding IS the capability / naming).
type fakeResolver struct {
	m map[string]kv.Binding
}

func bkey(fn v1.ObjectName, alias string) string { return string(fn) + "/" + alias }

func (b fakeResolver) Resolve(_ context.Context, _ v1.NamespaceName, fn v1.WorkloadRef, alias string) (kv.Binding, error) {
	if bd, ok := b.m[bkey(fn.Name, alias)]; ok {
		return bd, nil
	}
	return kv.Binding{}, fault.Forbiddenf("fakeResolver", "no kv binding for %s/%s", fn, alias)
}

// pdpStub is a test PDP (ADR-0074) emulating the cedar contract without the engine: kv::read is
// allowed only when (principal,store) is in readGrants (DEFAULT-DENY otherwise); kv::write is
// allowed only when the principal IS the table's owner (the built-in single-writer forbid). It also
// records the last request so a test can assert the connection-scoped per-function principal.
type pdpStub struct {
	readGrants map[string]bool // key: "<ns>/<fn>::<store>"
	owners     map[string]v1.ObjectName
	last       *auth.Request
}

func rgKey(ns v1.NamespaceName, fn v1.ObjectName, store v1.ObjectName) string {
	return string(ns) + "/" + string(fn) + "::" + string(store)
}

func (p *pdpStub) Authorize(_ context.Context, req auth.Request) (auth.Decision, error) {
	p.last = &req
	res := req.Resource
	pr := req.Identity.Principal
	if res == nil || pr == nil {
		return auth.Decision{Allowed: false, Reason: "no principal/resource"}, nil
	}
	switch req.Action {
	case auth.ActionKVRead:
		if p.readGrants[rgKey(pr.Namespace, pr.Name, res.Name)] {
			return auth.Decision{Allowed: true}, nil
		}
		return auth.Decision{Allowed: false, Reason: "default-deny: no read policy"}, nil
	case auth.ActionKVWrite:
		if owner, ok := p.owners[string(res.Name)+"/"+res.Path]; ok && owner == pr.Name {
			return auth.Decision{Allowed: true}, nil
		}
		return auth.Decision{Allowed: false, Reason: "not the table owner"}, nil
	default:
		return auth.Decision{Allowed: false, Reason: "unknown action"}, nil
	}
}

func newFacade(t *testing.T, b fakeResolver, pdp auth.Authorizer) *kv.Facade {
	t.Helper()
	f, err := kv.NewFacade(kv.FacadeDeps{KV: memory.New(), Resolver: b, Authorizer: pdp})
	require.NoError(t, err)
	return f
}

// allowAll lets the binding/caps scenarios exercise naming without re-testing authorization.
type allowAll struct{}

func (allowAll) Authorize(_ context.Context, _ auth.Request) (auth.Decision, error) {
	return auth.Decision{Allowed: true}, nil
}

// scenario: kv-binding-resolves — a Function with spec.kv {alias: customers, store: orders, table:
// customers}, when authorized, reads <ns>/orders/customers/k (the table sub-domain prefix).
func TestScenarioKVBindingResolves(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := fakeResolver{m: map[string]kv.Binding{
		bkey("customers-svc", "customers"): {Store: "orders", Table: "customers", Owner: v1.FunctionOwner("customers-svc"), MaxValueBytes: 1 << 20, MaxKeyBytes: 1024},
	}}
	f := newFacade(t, b, allowAll{})

	require.NoError(t, f.Put(ctx, "default", v1.FunctionOwner("customers-svc"), "customers", "alice", []byte("1")))
	v, found, err := f.Get(ctx, "default", v1.FunctionOwner("customers-svc"), "customers", "alice")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []byte("1"), v)

	keys, err := f.List(ctx, "default", v1.FunctionOwner("customers-svc"), "customers", "")
	require.NoError(t, err)
	require.Equal(t, []string{"alice"}, keys, "keys are stripped of <ns>/<store>/<table>/")
}

// scenario: unbound-access-denied — a function with no spec.kv entry for an alias is Forbidden on every
// verb (default-deny — the binding is the capability / naming, before the PDP is even consulted).
func TestScenarioUnboundAccessDenied(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFacade(t, fakeResolver{m: map[string]kv.Binding{}}, allowAll{}) // no bindings

	require.Equal(t, fault.Forbidden, fault.KindOf(f.Put(ctx, "default", v1.FunctionOwner("fn"), "b", "k", []byte("v"))))
	_, _, gerr := f.Get(ctx, "default", v1.FunctionOwner("fn"), "b", "k")
	require.Equal(t, fault.Forbidden, fault.KindOf(gerr))
	require.Equal(t, fault.Forbidden, fault.KindOf(f.Delete(ctx, "default", v1.FunctionOwner("fn"), "b", "k")))
	_, lerr := f.List(ctx, "default", v1.FunctionOwner("fn"), "b", "")
	require.Equal(t, fault.Forbidden, fault.KindOf(lerr))
}

// scenario: cedar-default-deny (facade PEP) — a bound caller whose binding RESOLVED is still
// Forbidden to read without a permitting Policy: authorization is the PDP, not the binding.
func TestScenarioFacadeReadDefaultDeny(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := fakeResolver{m: map[string]kv.Binding{
		bkey("reporting", "customers"): {Store: "orders", Table: "customers", Owner: v1.FunctionOwner("customers-svc"), MaxValueBytes: 1 << 20, MaxKeyBytes: 1024},
	}}
	pdp := &pdpStub{readGrants: map[string]bool{}, owners: map[string]v1.ObjectName{"orders/customers": "customers-svc"}}
	f := newFacade(t, b, pdp)

	_, _, gerr := f.Get(ctx, "default", v1.FunctionOwner("reporting"), "customers", "alice")
	require.Equal(t, fault.Forbidden, fault.KindOf(gerr), "read denied without a permitting Policy (default-deny)")
	_, lerr := f.List(ctx, "default", v1.FunctionOwner("reporting"), "customers", "")
	require.Equal(t, fault.Forbidden, fault.KindOf(lerr))
}

// scenario: cedar-permits-read (facade PEP) — once a Policy permits the caller kv::read on the store,
// the facade allows the get/list.
func TestScenarioFacadeReadAllowedWithPolicy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := fakeResolver{m: map[string]kv.Binding{
		bkey("customers-svc", "customers"): {Store: "orders", Table: "customers", Owner: v1.FunctionOwner("customers-svc"), MaxValueBytes: 1 << 20, MaxKeyBytes: 1024},
		bkey("reporting", "customers"):     {Store: "orders", Table: "customers", Owner: v1.FunctionOwner("customers-svc"), MaxValueBytes: 1 << 20, MaxKeyBytes: 1024},
	}}
	pdp := &pdpStub{
		readGrants: map[string]bool{rgKey("default", "reporting", "orders"): true},
		owners:     map[string]v1.ObjectName{"orders/customers": "customers-svc"},
	}
	f := newFacade(t, b, pdp)

	require.NoError(t, f.Put(ctx, "default", v1.FunctionOwner("customers-svc"), "customers", "alice", []byte("1")), "owner writes")
	v, found, err := f.Get(ctx, "default", v1.FunctionOwner("reporting"), "customers", "alice")
	require.NoError(t, err, "reporting reads with a permitting Policy")
	require.True(t, found)
	require.Equal(t, []byte("1"), v)
}

// scenario: owner-write-via-policy (facade PEP) — the owner's put/del succeeds; a non-owner write is
// Forbidden (the built-in single-writer forbid) even when it CAN read.
func TestScenarioFacadeOwnerWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := fakeResolver{m: map[string]kv.Binding{
		bkey("customers-svc", "customers"): {Store: "orders", Table: "customers", Owner: v1.FunctionOwner("customers-svc"), MaxValueBytes: 1 << 20, MaxKeyBytes: 1024},
		bkey("reporting", "customers"):     {Store: "orders", Table: "customers", Owner: v1.FunctionOwner("customers-svc"), MaxValueBytes: 1 << 20, MaxKeyBytes: 1024},
	}}
	pdp := &pdpStub{
		readGrants: map[string]bool{rgKey("default", "reporting", "orders"): true},
		owners:     map[string]v1.ObjectName{"orders/customers": "customers-svc"},
	}
	f := newFacade(t, b, pdp)

	require.NoError(t, f.Put(ctx, "default", v1.FunctionOwner("customers-svc"), "customers", "alice", []byte("1")), "owner writes")
	require.Equal(t, fault.Forbidden, fault.KindOf(f.Put(ctx, "default", v1.FunctionOwner("reporting"), "customers", "k", []byte("v"))), "non-owner write Forbidden")
	require.Equal(t, fault.Forbidden, fault.KindOf(f.Delete(ctx, "default", v1.FunctionOwner("reporting"), "customers", "alice")), "non-owner delete Forbidden")
}

// scenario: per-function-principal — the facade builds the PDP principal from the connection-scoped
// (ns, fn) it is handed (never from the request body): Function::"<ns>/<fn>".
func TestScenarioPerFunctionPrincipal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := fakeResolver{m: map[string]kv.Binding{
		bkey("customers-svc", "customers"): {Store: "orders", Table: "customers", Owner: v1.FunctionOwner("customers-svc"), MaxValueBytes: 1 << 20, MaxKeyBytes: 1024},
	}}
	pdp := &pdpStub{readGrants: map[string]bool{}, owners: map[string]v1.ObjectName{"orders/customers": "customers-svc"}}
	f := newFacade(t, b, pdp)

	_ = f.Put(ctx, "team-a", v1.FunctionOwner("customers-svc"), "customers", "k", []byte("v"))
	require.NotNil(t, pdp.last, "the facade consulted the PDP")
	require.NotNil(t, pdp.last.Identity.Principal)
	require.Equal(t, v1.KindFunction, pdp.last.Identity.Principal.Type)
	require.Equal(t, v1.NamespaceName("team-a"), pdp.last.Identity.Principal.Namespace)
	require.Equal(t, v1.ObjectName("customers-svc"), pdp.last.Identity.Principal.Name)
	require.Equal(t, auth.ActionKVWrite, pdp.last.Action)
	require.NotNil(t, pdp.last.Resource)
	require.Equal(t, "customers", pdp.last.Resource.Path, "resource is the KVTable (store + table path)")
}

// scenario: value-over-cap-rejected — a put exceeding the store's maxValueBytes (or over-long key) is
// PayloadTooLarge (ADR-0148), before the write reaches the driver (after authorization).
func TestScenarioValueOverCapRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := fakeResolver{m: map[string]kv.Binding{
		bkey("fn", "small"): {Store: "s", Table: "t", Owner: v1.FunctionOwner("fn"), MaxValueBytes: 4, MaxKeyBytes: 3},
	}}
	pdp := &pdpStub{owners: map[string]v1.ObjectName{"s/t": "fn"}}
	f := newFacade(t, b, pdp)

	require.NoError(t, f.Put(ctx, "default", v1.FunctionOwner("fn"), "small", "ok", []byte("abcd")), "at the cap is allowed")
	require.Equal(t, fault.PayloadTooLarge, fault.KindOf(f.Put(ctx, "default", v1.FunctionOwner("fn"), "small", "ok", []byte("abcde"))), "over value cap ⇒ PayloadTooLarge")
	require.Equal(t, fault.PayloadTooLarge, fault.KindOf(f.Put(ctx, "default", v1.FunctionOwner("fn"), "small", "abcd", []byte("x"))), "over key cap ⇒ PayloadTooLarge")
}

// TestIssue377_DeclaredKeyCapIsStorable — a maxKeyBytes a KVStore passes Validate with is a cap the durable
// engine stores: a key of exactly that size, under the longest <ns>/<store>/<table>/ prefix, goes through the
// facade into Badger, and one byte more is PayloadTooLarge before it reaches the driver.
func TestIssue377_DeclaredKeyCapIsStorable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	label := strings.Repeat("a", 63)
	ns, store, table := v1.NamespaceName(label), v1.ObjectName(label), label
	db, err := kvbadger.Open(t.TempDir(), kvbadger.WithSyncWrites(false), kvbadger.WithValueLogGCInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.(io.Closer).Close() })

	stored := 0
	for _, capBytes := range []int{64000, 65000, 100000} {
		ks := &v1.KVStore{
			TypeMeta:   v1.TypeMeta{APIVersion: v1.KindKVStore.GVK().APIVersion(), Kind: v1.KindKVStore},
			ObjectMeta: v1.ObjectMeta{Name: store, Namespace: ns, ResourceGroup: "rg1"},
			Spec:       v1.KVStoreSpec{Quota: v1.KVStoreQuota{MaxKeyBytes: capBytes}, Tables: []v1.KVTable{{Name: table, Owner: v1.FunctionOwner("fn")}}},
		}
		if ks.Validate() != nil {
			continue
		}
		b := fakeResolver{m: map[string]kv.Binding{
			bkey("fn", "b"): {Store: store, Table: table, Owner: v1.FunctionOwner("fn"), MaxValueBytes: ks.Spec.Quota.EffectiveMaxValueBytes(), MaxKeyBytes: ks.Spec.Quota.EffectiveMaxKeyBytes()},
		}}
		f, err := kv.NewFacade(kv.FacadeDeps{KV: db, Resolver: b, Authorizer: allowAll{}})
		require.NoError(t, err)
		require.NoErrorf(t, f.Put(ctx, ns, v1.FunctionOwner("fn"), "b", strings.Repeat("k", capBytes), []byte("v")),
			"store cap %d bytes passed Validate, so a key of that size must be stored", capBytes)
		require.Equal(t, fault.PayloadTooLarge, fault.KindOf(f.Put(ctx, ns, v1.FunctionOwner("fn"), "b", strings.Repeat("k", capBytes+1), []byte("v"))),
			"a key over the store cap is PayloadTooLarge")
		stored++
	}
	require.Positive(t, stored, "at least one cap must be accepted and stored")
}

// rawMeta serves objects as persisted, without the store's write-time Validate: a metastore written by an
// older release can hold a spec that today's Validate rejects.
type rawMeta map[v1.ObjectName]v1.Object

func (m rawMeta) Get(_ context.Context, gvk v1.GroupVersionKind, _ v1.NamespaceName, name v1.ObjectName) (v1.Object, error) {
	if o, ok := m[name]; ok && o.GroupVersionKind() == gvk {
		return o, nil
	}
	return nil, fault.NotFoundf("rawMeta", "%s %q not found", gvk.Kind, name)
}

// TestIssue461_StoredOverLimitCapsAreClamped — a KVStore persisted before #377/#169 can hold caps above
// MaxKeyBytesLimit/MaxValueBytesLimit. The resolved binding clamps them, so an over-limit key or value is
// PayloadTooLarge at the facade instead of reaching Badger (Internal) or the local API's put buffer; a get
// or delete of an over-limit key is PayloadTooLarge too (ADR-0148).
func TestIssue461_StoredOverLimitCapsAreClamped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ks := mkKVStore("legacy", v1.KVTable{Name: "t", Owner: v1.FunctionOwner("fn")})
	ks.Spec.Quota.MaxKeyBytes, ks.Spec.Quota.MaxValueBytes = 100000, 4<<20
	require.Error(t, ks.Validate(), "precondition: today's Validate rejects the stored caps")
	r, err := kv.NewResolver(rawMeta{
		"fn":     mkFunctionWithKV("fn", v1.FunctionKV{Alias: "b", Store: "legacy", Table: "t"}),
		"legacy": ks,
	})
	require.NoError(t, err)
	db, err := kvbadger.Open(t.TempDir(), kvbadger.WithSyncWrites(false), kvbadger.WithValueLogGCInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.(io.Closer).Close() })
	f, err := kv.NewFacade(kv.FacadeDeps{KV: db, Resolver: r, Authorizer: allowAll{}})
	require.NoError(t, err)

	err = f.Put(ctx, "default", v1.FunctionOwner("fn"), "b", strings.Repeat("k", 70000), []byte("v"))
	require.Equalf(t, fault.PayloadTooLarge, fault.KindOf(err), "a 70000-byte key is over MaxKeyBytesLimit: %.200v", err)
	_, _, err = f.Get(ctx, "default", v1.FunctionOwner("fn"), "b", strings.Repeat("k", 70000))
	require.Equalf(t, fault.PayloadTooLarge, fault.KindOf(err), "a get of a 70000-byte key: %.200v", err)
	err = f.Delete(ctx, "default", v1.FunctionOwner("fn"), "b", strings.Repeat("k", 70000))
	require.Equalf(t, fault.PayloadTooLarge, fault.KindOf(err), "a delete of a 70000-byte key: %.200v", err)
	err = f.Put(ctx, "default", v1.FunctionOwner("fn"), "b", "k", make([]byte, v1.MaxValueBytesLimit+1))
	require.Equalf(t, fault.PayloadTooLarge, fault.KindOf(err), "a value over MaxValueBytesLimit: %.200v", err)
	require.NoError(t, f.Put(ctx, "default", v1.FunctionOwner("fn"), "b", strings.Repeat("k", v1.MaxKeyBytesLimit), []byte("v")),
		"a key at MaxKeyBytesLimit is stored")
}

// scenario: kv-lowered-key-cap-keeps-keys — a key stored under maxKeyBytes 4096 stays readable and deletable
// after the cap is lowered to 1024: Get and Delete check only v1.MaxKeyBytesLimit (ADR-0148).
func TestScenarioKVLoweredKeyCapKeepsKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine := memory.New()
	facade := func(maxKeyBytes int) *kv.Facade {
		b := fakeResolver{m: map[string]kv.Binding{
			bkey("fn", "b"): {Store: "s", Table: "t", Owner: v1.FunctionOwner("fn"), MaxValueBytes: 1 << 20, MaxKeyBytes: maxKeyBytes},
		}}
		f, err := kv.NewFacade(kv.FacadeDeps{KV: engine, Resolver: b, Authorizer: allowAll{}})
		require.NoError(t, err)
		return f
	}
	key := strings.Repeat("k", 2000)
	require.NoError(t, facade(4096).Put(ctx, "default", v1.FunctionOwner("fn"), "b", key, []byte("v")))

	lowered := facade(1024)
	got, found, err := lowered.Get(ctx, "default", v1.FunctionOwner("fn"), "b", key)
	require.NoError(t, err)
	require.True(t, found, "a key stored under the higher cap is still readable")
	require.Equal(t, []byte("v"), got)
	require.Equal(t, fault.PayloadTooLarge, fault.KindOf(lowered.Put(ctx, "default", v1.FunctionOwner("fn"), "b", key, []byte("w"))),
		"the lowered cap still bounds a rewrite")
	require.NoError(t, lowered.Delete(ctx, "default", v1.FunctionOwner("fn"), "b", key))
	_, found, err = lowered.Get(ctx, "default", v1.FunctionOwner("fn"), "b", key)
	require.NoError(t, err)
	require.False(t, found, "the delete removed the key")
}

// scenario: kv-total-refused — a KVStore at its quota (ADR-0292) refuses a put with 507 before the write reaches the
// driver, still answers a get and a delete, and after the delete and the next measure takes the put.
func TestScenarioKVTotalRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := fakeResolver{m: map[string]kv.Binding{
		bkey("fn", "cache"): {Store: "s", Table: "t", Owner: v1.FunctionOwner("fn"), MaxValueBytes: 1 << 20, MaxKeyBytes: 1024},
	}}
	db := memory.New()
	book := quota.NewBook(clock.System(), nil)
	book.Register(v1.KindKVStore, quota.Source{
		Limit: func(context.Context, quota.Subject) (int64, bool, error) { return 64, true, nil },
		Measure: func(ctx context.Context, s quota.Subject) (int64, error) {
			return db.(kvstore.Usager).Usage(ctx, string(s.Namespace)+"/"+string(s.Name)+"/")
		},
	})
	f, err := kv.NewFacade(kv.FacadeDeps{KV: db, Resolver: b, Authorizer: &pdpStub{
		readGrants: map[string]bool{rgKey("default", "fn", "s"): true}, owners: map[string]v1.ObjectName{"s/t": "fn"}}, Quota: book})
	require.NoError(t, err)

	value := []byte(strings.Repeat("v", 30))
	require.NoError(t, f.Put(ctx, "default", v1.FunctionOwner("fn"), "cache", "a", value), "default/s/t/a and 30 bytes: 43 of 64")
	err = f.Put(ctx, "default", v1.FunctionOwner("fn"), "cache", "b", value)
	require.Equal(t, fault.InsufficientStorage, fault.KindOf(err), "%v", err)
	require.ErrorContains(t, err, "kvstore default/s holds 43 of its 64 bytes")
	_, found, err := db.Get(ctx, "default/s/t/b")
	require.NoError(t, err)
	require.False(t, found, "a refused put reaches no driver")
	require.NoError(t, f.Put(ctx, "default", v1.FunctionOwner("fn"), "cache", "a", value), "an overwrite of the same size fits on its credit")
	got, found, err := f.Get(ctx, "default", v1.FunctionOwner("fn"), "cache", "a")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, value, got)
	require.NoError(t, f.Delete(ctx, "default", v1.FunctionOwner("fn"), "cache", "a"))
	require.NoError(t, f.Put(ctx, "default", v1.FunctionOwner("fn"), "cache", "b", value), "a fresh measure sees the delete")
}

// scenario: floor-refuses-workload-writes (KV) — below the free-space floor a put gets 507 before it reaches the
// driver, while a get and a delete still work; above it again, the put lands (ADR-0296).
func TestFloorRefusesKVPut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := fakeResolver{m: map[string]kv.Binding{
		bkey("fn", "cache"): {Store: "s", Table: "t", Owner: v1.FunctionOwner("fn"), MaxValueBytes: 1 << 20, MaxKeyBytes: 1024},
	}}
	db := memory.New()
	var free atomic.Int64
	free.Store(3 << 30)
	clk := clock.NewManual(time.Unix(0, 0))
	floor := quota.NewFloor(func() (int64, error) { return free.Load(), nil }, 2<<30, clk, nil)
	f, err := kv.NewFacade(kv.FacadeDeps{KV: db, Resolver: b, Authorizer: &pdpStub{
		readGrants: map[string]bool{rgKey("default", "fn", "s"): true}, owners: map[string]v1.ObjectName{"s/t": "fn"}},
		Quota: floor.Guard(quota.None)})
	require.NoError(t, err)

	require.NoError(t, f.Put(ctx, "default", v1.FunctionOwner("fn"), "cache", "a", []byte("v")))
	free.Store(1 << 30)
	clk.Advance(time.Second)
	err = f.Put(ctx, "default", v1.FunctionOwner("fn"), "cache", "b", []byte("v"))
	require.Equal(t, fault.InsufficientStorage, fault.KindOf(err), "%v", err)
	_, found, err := db.Get(ctx, "default/s/t/b")
	require.NoError(t, err)
	require.False(t, found, "a refused put reaches no driver")
	got, found, err := f.Get(ctx, "default", v1.FunctionOwner("fn"), "cache", "a")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []byte("v"), got)
	require.NoError(t, f.Delete(ctx, "default", v1.FunctionOwner("fn"), "cache", "a"), "a delete is admitted below the floor")
	free.Store(3 << 30)
	clk.Advance(time.Second)
	require.NoError(t, f.Put(ctx, "default", v1.FunctionOwner("fn"), "cache", "b", []byte("v")), "above the floor again")
}
