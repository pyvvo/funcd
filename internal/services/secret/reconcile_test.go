package secret_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/health"
	"github.com/pyvvo/funcd/internal/kvstore"
	kvmemory "github.com/pyvvo/funcd/internal/kvstore/memory"
	"github.com/pyvvo/funcd/internal/platform/clock"
	"github.com/pyvvo/funcd/internal/platform/quarantine"
	kvsvc "github.com/pyvvo/funcd/internal/services/kv"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/internal/store"
	"github.com/pyvvo/funcd/internal/store/memory"
)

type storeRig struct {
	*secretsvc.Reconciler
	st store.Store
	kv kvstore.KV
}

func newStoreRig(t *testing.T, edit func(*secretsvc.ReconcilerDeps)) storeRig {
	t.Helper()
	r := storeRig{st: store.New(memory.New()), kv: kvmemory.New()}
	d := secretsvc.ReconcilerDeps{Store: r.st, KV: r.kv.(kvsvc.PrefixManager), Sealer: sealer(t, secretsvc.ModeMemory), Now: time.Now}
	if edit != nil {
		edit(&d)
	}
	var err error
	r.Reconciler, err = secretsvc.NewReconciler(d)
	require.NoError(t, err)
	return r
}

func (r storeRig) create(t *testing.T, sec *v1.Secret) {
	t.Helper()
	_, err := r.st.Create(t.Context(), sec)
	require.NoError(t, err)
}

func (r storeRig) pass(t *testing.T, name v1.ObjectName) *v1.Secret {
	t.Helper()
	_, err := r.Reconcile(t.Context(), controller.Request{GVK: v1.KindSecret.GVK(), Namespace: ns, Name: name})
	require.NoError(t, err)
	obj, err := r.st.Get(t.Context(), v1.KindSecret.GVK(), ns, name)
	if err != nil {
		return nil
	}
	return obj.(*v1.Secret)
}

func (r storeRig) keys(t *testing.T, prefix string) []string {
	t.Helper()
	keys, err := r.kv.List(t.Context(), prefix)
	require.NoError(t, err)
	return keys
}

// scenario: store-waits-for-its-server — a Store's status says how the server keeps values: Pending with the reason
// while it takes none, Ready else, with Encrypted False where they stay in plaintext (ADR-0379 Decision 5). A second
// pass writes nothing, and a config Secret gets no status.
func TestScenarioStoreWaitsForItsServer(t *testing.T) {
	t.Parallel()
	for mode, want := range map[secretsvc.Mode]struct {
		phase     v1.Phase
		reason    string
		encrypted bool // whether the condition Encrypted is there, False
	}{
		secretsvc.ModeNoKey:      {v1.PhasePending, "EncryptionKeyMissing", false},
		secretsvc.ModeKVInMemory: {v1.PhasePending, "KVInMemory", false},
		secretsvc.ModeSealed:     {v1.PhaseReady, "", false},
		secretsvc.ModePlain:      {v1.PhaseReady, "", true},
		secretsvc.ModeMemory:     {v1.PhaseReady, "", false},
	} {
		r := newStoreRig(t, func(d *secretsvc.ReconcilerDeps) { d.Sealer = sealer(t, mode) })
		r.create(t, secret("connections", v1.SecretSpec{Type: v1.SecretTypeStore}))
		r.create(t, secret("bank-api", v1.SecretSpec{Data: map[string][]byte{"K": []byte("v")}}))
		got := r.pass(t, "connections")
		require.Equal(t, want.phase, got.Status.Phase, "mode %d", mode)
		ready, _ := got.Status.Conditions.Get("Ready")
		require.Equal(t, want.reason, ready.Reason, "mode %d", mode)
		require.Equal(t, want.phase == v1.PhaseReady, ready.Status == v1.ConditionTrue, "mode %d", mode)
		enc, has := got.Status.Conditions.Get("Encrypted")
		require.Equal(t, want.encrypted, has, "mode %d", mode)
		if has {
			require.Equal(t, v1.ConditionFalse, enc.Status)
		}
		require.Equal(t, got.ResourceVersion, r.pass(t, "connections").ResourceVersion, "a second pass writes nothing")
		require.Equal(t, v1.SecretStatus{}, r.pass(t, "bank-api").Status)
	}
}

// A server that gets a key drops a Store's Encrypted condition.
func TestEncryptedGoesOnceSealed(t *testing.T) {
	t.Parallel()
	r := newStoreRig(t, func(d *secretsvc.ReconcilerDeps) { d.Sealer = sealer(t, secretsvc.ModePlain) })
	r.create(t, secret("connections", v1.SecretSpec{Type: v1.SecretTypeStore}))
	r.pass(t, "connections")
	sealed, err := secretsvc.NewReconciler(secretsvc.ReconcilerDeps{Store: r.st, Sealer: sealer(t, secretsvc.ModeSealed), Now: time.Now})
	require.NoError(t, err)
	r.Reconciler = sealed
	_, has := r.pass(t, "connections").Status.Conditions.Get("Encrypted")
	require.False(t, has)
}

// The KV probe degrades a Store as it does a KVStore (ADR-0215, ADR-0379 Decision 5).
func TestStoreFollowsTheKVProbe(t *testing.T) {
	t.Parallel()
	prober, err := health.NewProber(clock.System(), time.Hour, time.Second, map[health.Target]health.Probe{
		health.TargetKV: func(context.Context) error { return errors.New("disk gone") }}, nil)
	require.NoError(t, err)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	prober.Start(ctx)
	require.Eventually(t, func() bool { return !prober.Result(health.TargetKV).Healthy }, 5*time.Second, time.Millisecond)
	r := newStoreRig(t, func(d *secretsvc.ReconcilerDeps) { d.Health = prober })
	r.create(t, secret("connections", v1.SecretSpec{Type: v1.SecretTypeStore}))
	got := r.pass(t, "connections")
	require.Equal(t, v1.PhaseDegraded, got.Status.Phase)
	ready, _ := got.Status.Conditions.Get("Ready")
	require.Equal(t, health.ReasonStorageUnreachable, ready.Reason)
}

// The entries of a Store that is gone go with it, and no other Store's; those whose name a config Secret took move
// aside instead, but not while the platform is held (ADR-0379 Decision 9).
func TestReconcileEndsADeletedStoresEntries(t *testing.T) {
	t.Parallel()
	held := false
	r := newStoreRig(t, func(d *secretsvc.ReconcilerDeps) { d.Hold = holdFunc(func() bool { return held }) })
	for _, k := range []string{".secret/team-a/gone/a", ".secret/team-a/gone2/a", ".secret/team-a/taken/a"} {
		require.NoError(t, r.kv.Put(t.Context(), k, []byte("\x00v")))
	}
	r.pass(t, "gone")
	require.Equal(t, []string{".secret/team-a/gone2/a", ".secret/team-a/taken/a"}, r.keys(t, ".secret/"))

	r.create(t, secret("taken", v1.SecretSpec{Data: map[string][]byte{"K": []byte("v")}}))
	held = true
	r.pass(t, "taken")
	require.Len(t, r.keys(t, ".secret/team-a/taken/"), 1, "a held start keeps what a restore brought back")
	held = false
	r.pass(t, "taken")
	require.Empty(t, r.keys(t, ".secret/team-a/taken/"))
	require.Len(t, r.keys(t, ".quarantine.secret/team-a/taken/"), 2, "its state and its one key")
}

type holdFunc func() bool

func (f holdFunc) Held() bool            { return f() }
func (f holdFunc) ReleasedAt() time.Time { return time.Time{} }

// A start moves aside the entries of each Store that no Store object names, a config Secret of that name counting as
// none; the entry returns into a Store of the name and opens there. A KVStore's reclaim leaves both spaces alone
// (ADR-0379 Decisions 3 and 9).
func TestReclaimQuarantinesOrphanedEntries(t *testing.T) {
	t.Parallel()
	r := newStoreRig(t, nil)
	e := secretsvc.NewEntries(r.kv, sealer(t, secretsvc.ModeSealed))
	for _, name := range []v1.ObjectName{"kept", "gone", "taken"} {
		require.NoError(t, e.Put(t.Context(), ns, name, "lea/drive", []byte("t-"+string(name))))
	}
	require.NoError(t, r.kv.Put(t.Context(), "team-a/notes/t/k", []byte("a KVStore's")))
	r.create(t, secret("kept", v1.SecretSpec{Type: v1.SecretTypeStore}))
	r.create(t, secret("taken", v1.SecretSpec{Data: map[string][]byte{"K": []byte("v")}}))

	orphans, err := r.Deleted(t.Context())
	require.NoError(t, err)
	require.Equal(t, []v1.ObjectRef{{Kind: v1.KindSecret, Namespace: ns, Name: "gone"}, {Kind: v1.KindSecret, Namespace: ns, Name: "taken"}}, orphans)
	require.NoError(t, r.ReclaimDeleted(t.Context(), time.Now()))
	require.Equal(t, []string{".secret/team-a/kept/lea/drive"}, r.keys(t, ".secret/"))
	require.Len(t, r.keys(t, "team-a/"), 1, "a KVStore's keys are not this kind's")

	kv, err := kvsvc.NewReconciler(kvsvc.ReconcilerDeps{Store: r.st, KV: r.kv.(kvsvc.PrefixManager)})
	require.NoError(t, err)
	require.NoError(t, kv.ReclaimDeleted(t.Context(), time.Now()))
	require.Len(t, r.keys(t, ".secret/"), 1, "nor are a Store's a KVStore's")
	listed, err := kv.Quarantine().List(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1, "only the KVStore's own")

	entries, err := r.Quarantine().List(t.Context())
	require.NoError(t, err)
	require.Len(t, entries, 2)
	ref := quarantine.Ref{ObjectRef: v1.ObjectRef{Kind: v1.KindSecret, Namespace: ns, Name: "gone"}}
	require.Equal(t, ref, entries[0].Ref)
	r.create(t, secret("gone", v1.SecretSpec{Type: v1.SecretTypeStore}))
	require.NoError(t, r.Quarantine().Return(t.Context(), ref, time.Time{}))
	v, found, err := e.Get(t.Context(), ns, "gone", "lea/drive")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "t-gone", string(v), "an entry opens again where it was sealed")
}
