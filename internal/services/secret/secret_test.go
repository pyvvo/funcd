package secret_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/auth"
	"github.com/pyvvo/funcd/internal/kvstore"
	kvmemory "github.com/pyvvo/funcd/internal/kvstore/memory"
	"github.com/pyvvo/funcd/internal/platform/clock"
	"github.com/pyvvo/funcd/internal/quota"
	"github.com/pyvvo/funcd/internal/secrets"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/internal/store"
	"github.com/pyvvo/funcd/internal/store/memory"
)

const ns = v1.NamespaceName("team-a")

// recordingResolver answers every config Secret with one key, allows every call unless deny is set, and records the
// principal each one carries.
type recordingResolver struct {
	mu         sync.Mutex
	principals []*auth.EntityRef
	deny       error
}

func (r *recordingResolver) record(p *auth.EntityRef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.principals = append(r.principals, p)
	return r.deny
}

func (r *recordingResolver) ResolveEnv(_ context.Context, id auth.Identity, _ v1.NamespaceName, names []string) (map[string]string, error) {
	out := map[string]string{}
	for _, n := range names {
		out[n] = "v"
	}
	return out, r.record(id.Principal)
}

func (r *recordingResolver) CheckRead(_ context.Context, id auth.Identity, _ v1.NamespaceName, _ string) error {
	return r.record(id.Principal)
}

func (r *recordingResolver) CheckWrite(_ context.Context, id auth.Identity, _ v1.NamespaceName, _ string) error {
	return r.record(id.Principal)
}

func secret(name v1.ObjectName, spec v1.SecretSpec) *v1.Secret {
	obj, _ := v1.NewObject(v1.KindSecret)
	sec := obj.(*v1.Secret)
	sec.Name, sec.Namespace, sec.ResourceGroup, sec.Spec = name, ns, "rg1", spec
	return sec
}

// newStore holds, in team-a, Store connections, owned by connect, config Secret bank-api (API_KEY k, FUNCD_X x), and
// Functions connect and sync, which bind both, dangling, which binds a Secret that does not exist, and stranger, which
// binds nothing.
func newStore(t *testing.T, quota v1.KVStoreQuota) store.Store {
	t.Helper()
	st := store.New(memory.New())
	create := func(o v1.Object) {
		_, err := st.Create(t.Context(), o)
		require.NoError(t, err)
	}
	create(secret("connections", v1.SecretSpec{Type: v1.SecretTypeStore, Owner: v1.FunctionOwner("connect"), Quota: quota}))
	create(secret("bank-api", v1.SecretSpec{Data: map[string][]byte{"API_KEY": []byte("k"), "FUNCD_X": []byte("x")}}))
	for name, bound := range map[v1.ObjectName][]v1.ObjectName{"connect": {"connections", "bank-api"},
		"sync": {"connections", "bank-api"}, "dangling": {"nope"}, "stranger": nil} {
		create(function(name, bound))
	}
	return st
}

func function(name v1.ObjectName, bound []v1.ObjectName) *v1.Function {
	obj, _ := v1.NewObject(v1.KindFunction)
	fn := obj.(*v1.Function)
	fn.Name, fn.Namespace, fn.ResourceGroup = name, ns, "rg1"
	fn.Spec.Runtime, fn.Spec.Handler, fn.Spec.Image = "nodejs22", "handle", "file:///unused.mjs"
	fn.Spec.Bindings.Secret = bound
	return fn
}

type rig struct {
	*secretsvc.Facade
	st  store.Store
	kv  kvstore.KV
	res *recordingResolver
}

func newRig(t *testing.T, mode secretsvc.Mode, chk quota.Checker, q v1.KVStoreQuota) rig {
	t.Helper()
	r := rig{st: newStore(t, q), kv: kvmemory.New(), res: &recordingResolver{}}
	var err error
	r.Facade, err = secretsvc.NewFacade(secretsvc.Deps{Store: r.st, Resolver: r.res, Entries: secretsvc.NewEntries(r.kv, sealer(t, mode)), KV: r.kv, Quota: chk})
	require.NoError(t, err)
	return r
}

func cause(t *testing.T, want *fault.KnownCause, err error, msg string) {
	t.Helper()
	require.ErrorIs(t, err, want, "%s: %v", msg, err)
}

// The facade reads the config Secrets, and answers the readiness check, as the calling Function (ADR-0321 Decisions 3
// and 4).
func TestFacadeAsksAsTheCallingFunction(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretsvc.ModeMemory, nil, v1.KVStoreQuota{})
	keys, err := r.List(t.Context(), ns, v1.FunctionOwner("sync"))
	require.NoError(t, err)
	require.Equal(t, []string{"bank-api", "connections"}, keys)
	require.NoError(t, r.CheckRead(t.Context(), ns, v1.FunctionOwner("sync"), "bank-api"))
	want := &auth.EntityRef{Type: v1.KindFunction, Namespace: ns, Name: "sync"}
	require.Equal(t, []*auth.EntityRef{want, want}, r.res.principals)
}

// ADR-0351 Decision 2: a Job's worker reads and writes the Secrets the Job binds, asked as the Job, never those of the
// Function of its name nor as it; a caller of another kind is refused.
func TestFacadeAsksAsTheCallingJob(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretsvc.ModeMemory, nil, v1.KVStoreQuota{})
	obj, _ := v1.NewObject(v1.KindJob)
	job := obj.(*v1.Job)
	job.Name, job.Namespace, job.ResourceGroup = "connect", ns, "rg1"
	job.Spec.Runtime, job.Spec.Handler, job.Spec.Image = "nodejs22", "handle", "file:///unused.mjs"
	job.Spec.Bindings.Secret = []v1.ObjectName{"job-keys"}
	_, err := r.st.Create(t.Context(), job)
	require.NoError(t, err)

	keys, err := r.List(t.Context(), ns, v1.JobOwner("connect"))
	require.NoError(t, err)
	require.Equal(t, []string{"job-keys"}, keys)
	cause(t, secrets.ErrNoBinding, r.Put(t.Context(), ns, v1.JobOwner("connect"), "connections", "a", "x"), "the Function's Store is not the Job's")
	require.Equal(t, []*auth.EntityRef{{Type: v1.KindJob, Namespace: ns, Name: "connect"}}, r.res.principals)
	_, err = r.List(t.Context(), ns, v1.LakeOwner("connect"))
	require.Equal(t, fault.Forbidden, fault.KindOf(err), "a caller of another kind: %v", err)
}

// scenario: store-entry-round-trip — the owner puts a key with a slash, and another Function's next read of the named
// Store returns it, lists it by prefix, and finds nothing without naming the Store; the Store's object does not change
// (ADR-0379 Decisions 3 and 6). Each call asks as its caller, and an unbound Secret is refused before any decision.
func TestScenarioStoreEntryRoundTrip(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretsvc.ModeMemory, nil, v1.KVStoreQuota{})
	ctx, connect, sync := t.Context(), v1.FunctionOwner("connect"), v1.FunctionOwner("sync")
	before, err := r.st.Get(ctx, v1.KindSecret.GVK(), ns, "connections")
	require.NoError(t, err)

	require.NoError(t, r.Put(ctx, ns, connect, "connections", "lea/drive/s42", "t1"))
	require.NoError(t, r.Put(ctx, ns, connect, "connections", "max/mail/s7", "t2"))
	v, found, err := r.GetFrom(ctx, ns, sync, "connections", "lea/drive/s42")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "t1", v)
	keys, err := r.ListFrom(ctx, ns, sync, "connections", "lea/")
	require.NoError(t, err)
	require.Equal(t, []string{"lea/drive/s42"}, keys)
	_, found, err = r.Get(ctx, ns, sync, "lea/drive/s42")
	require.NoError(t, err)
	require.False(t, found, "a read that names no Secret opens no Store")

	require.NoError(t, r.Delete(ctx, ns, connect, "connections", "lea/drive/s42"))
	require.NoError(t, r.Delete(ctx, ns, connect, "connections", "lea/drive/s42"), "a missing key's delete")
	_, found, err = r.GetFrom(ctx, ns, sync, "connections", "lea/drive/s42")
	require.NoError(t, err)
	require.False(t, found)

	after, err := r.st.Get(ctx, v1.KindSecret.GVK(), ns, "connections")
	require.NoError(t, err)
	require.Equal(t, before, after, "a write changes no object")
	asked := len(r.res.principals)
	cause(t, secrets.ErrNoBinding, r.Put(ctx, ns, v1.FunctionOwner("stranger"), "connections", "a", "x"), "a Secret the caller does not bind")
	require.Len(t, r.res.principals, asked, "an unbound Secret is refused before any decision")
}

// scenario: config-secret-refuses-a-write — a config Secret takes no workload's write, whatever the PDP allows, and is
// read by name but for a FUNCD_ key (ADR-0379 Decisions 2 and 6).
func TestScenarioConfigSecretRefusesAWrite(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretsvc.ModeMemory, nil, v1.KVStoreQuota{})
	ctx, connect := t.Context(), v1.FunctionOwner("connect")
	cause(t, secrets.ErrConfigReadOnly, r.Put(ctx, ns, connect, "bank-api", "API_KEY", "x"), "put")
	cause(t, secrets.ErrConfigReadOnly, r.Delete(ctx, ns, connect, "bank-api", "API_KEY"), "delete")
	v, found, err := r.GetFrom(ctx, ns, connect, "bank-api", "API_KEY")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "k", v)
	_, found, err = r.GetFrom(ctx, ns, connect, "bank-api", "FUNCD_X")
	require.NoError(t, err)
	require.False(t, found, "a FUNCD_ key reads as missing")
	keys, err := r.ListFrom(ctx, ns, connect, "bank-api", "")
	require.NoError(t, err)
	require.Equal(t, []string{"API_KEY"}, keys)
	keys, err = r.ListFrom(ctx, ns, connect, "bank-api", "Z")
	require.NoError(t, err)
	require.Equal(t, []string{}, keys, "never nil")
}

// scenario: missing-is-not-failed — only a key that does not exist is found false: a missing caller, a missing Secret, a
// denied read, and a server that takes no value each fail (ADR-0379 Decisions 5 and 6).
func TestScenarioMissingIsNotFailed(t *testing.T) {
	t.Parallel()
	calls := func(r rig, fn v1.ObjectName, binding string) map[string]error {
		ctx, who := t.Context(), v1.FunctionOwner(fn)
		_, _, get := r.GetFrom(ctx, ns, who, binding, "a")
		_, list := r.ListFrom(ctx, ns, who, binding, "")
		return map[string]error{"get": get, "list": list, "put": r.Put(ctx, ns, who, binding, "a", "v"), "delete": r.Delete(ctx, ns, who, binding, "a")}
	}
	r := newRig(t, secretsvc.ModeMemory, nil, v1.KVStoreQuota{})
	for verb, err := range calls(r, "connect", "connections") {
		require.NoError(t, err, verb)
	}
	for verb, err := range calls(r, "ghost", "connections") {
		cause(t, secrets.ErrCallerMissing, err, verb)
	}
	for verb, err := range calls(r, "dangling", "nope") {
		cause(t, secrets.ErrSecretMissing, err, verb)
	}
	r.res.deny = secrets.ErrReadDenied.Errorf("test", "denied")
	for verb, err := range calls(r, "connect", "connections") {
		cause(t, secrets.ErrReadDenied, err, verb)
	}
	for mode, reason := range map[secretsvc.Mode]string{secretsvc.ModeNoKey: "EncryptionKeyMissing", secretsvc.ModeKVInMemory: "KVInMemory"} {
		for verb, err := range calls(newRig(t, mode, nil, v1.KVStoreQuota{}), "connect", "connections") {
			cause(t, secrets.ErrStoreNotReady, err, verb)
			require.ErrorContains(t, err, reason, verb)
		}
	}
	for _, c := range []*fault.KnownCause{secrets.ErrCallerMissing, secrets.ErrSecretMissing, secrets.ErrNoBinding, secrets.ErrConfigReadOnly} {
		require.Equal(t, fault.Forbidden, fault.KindOf(c.Errorf("test", "x")), "404 is only a key that does not exist")
	}
}

// Every one of many writes at once stays: a put is one write of the KV engine (ADR-0379 Decision 3).
func TestStoreTakesWritesAtOnce(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretsvc.ModeSealed, nil, v1.KVStoreQuota{})
	const writers = 20
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			errs[i] = r.Put(t.Context(), ns, v1.FunctionOwner("connect"), "connections", fmt.Sprintf("s%02d", i), "v")
		})
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "%d", i)
	}
	keys, err := r.ListFrom(t.Context(), ns, v1.FunctionOwner("sync"), "connections", "")
	require.NoError(t, err)
	require.Len(t, keys, writers)
}

// A Store has a KVStore's caps on a key and a value, and its quota, which counts what the KV engine keeps (ADR-0379
// Decision 7); a value is text.
func TestStoreCapsAndQuota(t *testing.T) {
	t.Parallel()
	kv := kvmemory.New()
	st := newStore(t, v1.KVStoreQuota{SizeQuota: v1.SizeQuota{MaxBytes: 300}, MaxKeyBytes: 8, MaxValueBytes: 100})
	book := quota.NewBook(clock.System(), nil)
	book.Register(v1.KindSecret, quota.Source{
		Limit: func(context.Context, quota.Subject) (int64, bool, error) { return 300, true, nil },
		Measure: func(ctx context.Context, s quota.Subject) (int64, error) {
			return kv.(kvstore.Usager).Usage(ctx, secretsvc.Stores.Prefix(s.Namespace, s.Name))
		},
	})
	f, err := secretsvc.NewFacade(secretsvc.Deps{Store: st, Resolver: &recordingResolver{}, Entries: secretsvc.NewEntries(kv, sealer(t, secretsvc.ModeSealed)), KV: kv, Quota: book})
	require.NoError(t, err)
	put := func(key, value string) error {
		return f.Put(t.Context(), ns, v1.FunctionOwner("connect"), "connections", key, value)
	}
	cause(t, kvstore.ErrKeyOverCap, put("123456789", "v"), "a key of 9 bytes")
	cause(t, kvstore.ErrValueOverCap, put("a", strings.Repeat("v", 101)), "a value of 101 bytes")
	cause(t, secrets.ErrValueNotText, put("a", "v\x00"), "a NUL")
	cause(t, secrets.ErrValueNotText, put("a", "\xff"), "not UTF-8")
	require.NoError(t, put("a", strings.Repeat("v", 100)))
	require.NoError(t, put("a", strings.Repeat("w", 100)), "a value replaces its own size")
	cause(t, quota.ErrExceeded, put("b", strings.Repeat("v", 100)), "over 300 bytes in all")
	require.NoError(t, f.Delete(t.Context(), ns, v1.FunctionOwner("connect"), "connections", "a"))
	require.NoError(t, put("b", strings.Repeat("v", 100)), "a delete makes room")
}

// The readiness check finds a bound Store not ready until its status is, with the reason; a config Secret and a missing
// one pass, as before (ADR-0379 Decision 11).
func TestCheckReadAsksTheStoresState(t *testing.T) {
	t.Parallel()
	r := newRig(t, secretsvc.ModeMemory, nil, v1.KVStoreQuota{})
	check := func(name string) error { return r.CheckRead(t.Context(), ns, v1.FunctionOwner("sync"), name) }
	require.NoError(t, check("bank-api"))
	require.NoError(t, check("nope"))
	cause(t, secrets.ErrStoreNotReady, check("connections"), "no status yet")

	obj, err := r.st.Get(t.Context(), v1.KindSecret.GVK(), ns, "connections")
	require.NoError(t, err)
	sec := obj.(*v1.Secret)
	sec.Status.Conditions.Set(v1.Condition{Type: "Ready", Status: v1.ConditionFalse, Reason: "KVInMemory", Message: "set kvstore.engine: badger"})
	obj, err = r.st.Update(t.Context(), sec)
	require.NoError(t, err)
	require.ErrorContains(t, check("connections"), "set kvstore.engine: badger")
	sec = obj.(*v1.Secret)
	sec.Status.Conditions.Set(v1.Condition{Type: "Ready", Status: v1.ConditionTrue})
	_, err = r.st.Update(t.Context(), sec)
	require.NoError(t, err)
	require.NoError(t, check("connections"))
}
