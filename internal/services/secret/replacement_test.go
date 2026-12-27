package secret_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/backup/envelope"
	"github.com/pyvvo/funcd/internal/blob/gocloud"
	"github.com/pyvvo/funcd/internal/kvstore"
	kvbadger "github.com/pyvvo/funcd/internal/kvstore/badger"
	kvmemory "github.com/pyvvo/funcd/internal/kvstore/memory"
	"github.com/pyvvo/funcd/internal/quota"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	kvsvc "github.com/pyvvo/funcd/internal/services/kv"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/internal/snapshot"
	"github.com/pyvvo/funcd/internal/store"
	"github.com/pyvvo/funcd/internal/store/memory"
)

// The keys of a server before, after and during a change of k1 for k2, and during one that gives it k1 as its first.
func onlyK1() aesgcm.Keys { return aesgcm.Keys{Current: key(1)} }
func onlyK2() aesgcm.Keys { return aesgcm.Keys{Current: key(2)} }
func k1ToK2() aesgcm.Keys { return aesgcm.Keys{Current: key(2), Previous: key(1)} }
func toK1() aesgcm.Keys   { return aesgcm.Keys{Current: key(1), PreviousNone: true} }

const (
	liveRecord        = ".secret/team-a/connections/lea"
	quarantinedAt     = ".quarantine.secret/team-a/old/20261227T000000.000Z/data/max"
	quarantinedRecord = ".secret/team-a/old/max"
	quarantineState   = ".quarantine.secret/team-a/old/20261227T000000.000Z/state"
)

// changeRig is a server's stored Secret values: its metastore engine and its KV engine, which outlive a start.
type changeRig struct {
	meta store.Engine
	kv   kvstore.KV
}

func newChangeRig(t *testing.T, kv kvstore.KV) changeRig {
	t.Helper()
	if c, ok := kv.(io.Closer); ok {
		t.Cleanup(func() { _ = c.Close() })
	}
	return changeRig{meta: memory.New(), kv: kv}
}

// under is the metastore as a start with keys opens it.
func (r changeRig) under(t *testing.T, keys aesgcm.Keys) store.Store {
	t.Helper()
	if keys.Current == nil {
		return store.New(r.meta)
	}
	ring, err := aesgcm.NewKeyring(keys)
	require.NoError(t, err)
	return store.New(r.meta, store.WithEncryptor([]v1.Kind{v1.KindSecret}, ring))
}

// fill stores a config Secret, two values of a Store and one of a quarantined Store, as a server with s's keys does.
func (r changeRig) fill(t *testing.T, keys aesgcm.Keys, s secretsvc.Sealer) {
	t.Helper()
	ctx := t.Context()
	_, err := r.under(t, keys).Create(ctx, secret("bank-api", v1.SecretSpec{Data: map[string][]byte{"TOKEN": []byte("t0p")}}))
	require.NoError(t, err)
	for at, record := range map[string]string{liveRecord: liveRecord, liveRecord + "/2": liveRecord + "/2", quarantinedAt: quarantinedRecord} {
		stored, err := s.Seal(record, []byte("value of "+record))
		require.NoError(t, err)
		require.NoError(t, r.kv.Put(ctx, at, stored))
	}
	require.NoError(t, r.kv.Put(ctx, quarantineState, []byte("kept")))
}

// opens requires every stored value to open under keys alone, and returns each Store's value by where it is kept.
func (r changeRig) opens(t *testing.T, keys aesgcm.Keys) map[string]string {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, secretsvc.CheckKeys(ctx, r.kv, keys))
	l, err := r.under(t, keys).List(ctx, v1.KindSecret.GVK(), store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, l.Items, 1)
	require.Equal(t, "t0p", string(l.Items[0].(*v1.Secret).Spec.Data["TOKEN"]))
	s := sealerOf(t, secretsvc.ModeSealed, keys)
	out := map[string]string{}
	at, err := r.kv.List(ctx, ".")
	require.NoError(t, err)
	for _, k := range at {
		record, ok := secretsvc.Stores.Record(k)
		if !ok {
			continue
		}
		stored, _, err := r.kv.Get(ctx, k)
		require.NoError(t, err)
		v, err := s.Open(record, stored)
		require.NoError(t, err, k)
		out[k] = string(v)
	}
	return out
}

func (r changeRig) deps(t *testing.T, keys aesgcm.Keys, log io.Writer) secretsvc.ReplacementDeps {
	t.Helper()
	return secretsvc.ReplacementDeps{Metastore: r.under(t, keys).(store.KeyReplacer), KV: r.kv,
		Stores: sealerOf(t, secretsvc.ModeSealed, keys), Logger: slog.New(slog.NewTextHandler(log, nil))}
}

const nothingLeft = "nothing needs the previous key"

// ADR-0380 Decision 4, from another key and from none, on each driver: a pass moves every value under the current key,
// the quarantined ones and the config Secrets too, and says so. The next start finds nothing to move and says the same.
func TestReplacementMovesEveryValue(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		keys, before, after aesgcm.Keys
		mode                secretsvc.Mode
	}{
		"another key":   {k1ToK2(), onlyK1(), onlyK2(), secretsvc.ModeSealed},
		"the first key": {toK1(), aesgcm.Keys{}, onlyK1(), secretsvc.ModePlain},
	} {
		for driver, kv := range map[string]kvstore.KV{"memory": kvmemory.New(), "badger": openBadger(t, t.TempDir())} {
			t.Run(name+" on "+driver, func(t *testing.T) {
				t.Parallel()
				r := newChangeRig(t, kv)
				r.fill(t, tc.before, sealerOf(t, tc.mode, tc.before))
				require.Error(t, secretsvc.CheckKeys(t.Context(), r.kv, tc.after))
				require.Equal(t, r.opens(t, tc.keys)[liveRecord], "value of "+liveRecord, "both open before the pass")

				for _, moved := range []string{"values=4", "values=0"} {
					change := secretsvc.NewReplacement(tc.keys)
					require.True(t, change.Pending(), "from its start")
					var logs bytes.Buffer
					change.Run(t.Context(), r.deps(t, tc.keys, &logs))
					require.False(t, change.Pending())
					require.Contains(t, logs.String(), nothingLeft)
					require.Contains(t, logs.String(), "remove secrets.previous")
					require.Contains(t, logs.String(), moved)
					require.NotContains(t, logs.String(), "value of")
				}
				require.Equal(t, map[string]string{liveRecord: "value of " + liveRecord, liveRecord + "/2": "value of " + liveRecord + "/2",
					quarantinedAt: "value of " + quarantinedRecord}, r.opens(t, tc.after))
				state, _, err := r.kv.Get(t.Context(), quarantineState)
				require.NoError(t, err)
				require.Equal(t, "kept", string(state), "the quarantine's state is no value")
			})
		}
	}
}

// ADR-0380 Decision 1: keys that name no previous one describe no change, so nothing runs and nothing is said.
func TestReplacementOfNothing(t *testing.T) {
	t.Parallel()
	for _, keys := range []aesgcm.Keys{{}, onlyK1()} {
		change := secretsvc.NewReplacement(keys)
		require.False(t, change.Pending())
		change.Run(t.Context(), secretsvc.ReplacementDeps{}) // it needs nothing
	}
}

// A server whose KV engine keeps its data in memory still has config Secrets on disk: the change moves those (ADR-0380
// Decision 4).
func TestReplacementWithTheKVInMemory(t *testing.T) {
	t.Parallel()
	r := newChangeRig(t, kvmemory.New())
	_, err := r.under(t, onlyK1()).Create(t.Context(), secret("bank-api", v1.SecretSpec{Data: map[string][]byte{"TOKEN": []byte("t0p")}}))
	require.NoError(t, err)
	change := secretsvc.NewReplacement(k1ToK2())
	require.True(t, change.Pending())
	var logs bytes.Buffer
	d := r.deps(t, k1ToK2(), &logs)
	d.Stores = sealerOf(t, secretsvc.ModeKVInMemory, k1ToK2())
	change.Run(t.Context(), d)
	require.Contains(t, logs.String(), "values=1")
	require.False(t, change.Pending())
	require.Empty(t, r.opens(t, onlyK2()))
}

// racingKV runs on once, for each key it names, between the pass's read of it and its write.
type racingKV struct {
	kvstore.KV
	on   map[string]func()
	once sync.Map
}

func (k *racingKV) GetEntry(ctx context.Context, key string) (kvstore.Entry, bool, error) {
	e, found, err := k.KV.(kvstore.Conditional).GetEntry(ctx, key)
	if race := k.on[key]; race != nil {
		if _, ran := k.once.LoadOrStore(key, true); !ran {
			race()
		}
	}
	return e, found, err
}

func (k *racingKV) PutIf(ctx context.Context, key string, v []byte, w kvstore.Write) (kvstore.Result, error) {
	return k.KV.(kvstore.Conditional).PutIf(ctx, key, v, w)
}

func (k *racingKV) DeleteIf(ctx context.Context, key, version string) (kvstore.Result, error) {
	return k.KV.(kvstore.Conditional).DeleteIf(ctx, key, version)
}

func (k *racingKV) SnapshotPrefix(prefix string) snapshot.Source {
	return k.KV.(interface{ SnapshotPrefix(string) snapshot.Source }).SnapshotPrefix(prefix)
}

// scenario: write-during-the-change — a workload puts one key and deletes another between the pass's read and its write
// of each: both writes stand.
//
// oracle: docs/design/secret/key-replacement.fizz#NoWriteLost
func TestScenarioWriteDuringTheChange(t *testing.T) {
	t.Parallel()
	for driver, kv := range map[string]kvstore.KV{"memory": kvmemory.New(), "badger": openBadger(t, t.TempDir())} {
		t.Run(driver, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			r := newChangeRig(t, kv)
			r.fill(t, onlyK1(), sealerOf(t, secretsvc.ModeSealed, onlyK1()))
			workload := secretsvc.NewEntries(r.kv, sealerOf(t, secretsvc.ModeSealed, k1ToK2()))
			var logs bytes.Buffer
			d := r.deps(t, k1ToK2(), &logs)
			d.KV = &racingKV{KV: r.kv, on: map[string]func(){
				liveRecord:        func() { require.NoError(t, workload.Put(ctx, ns, "connections", "lea", []byte("renewed"))) },
				liveRecord + "/2": func() { require.NoError(t, workload.Delete(ctx, ns, "connections", "lea/2")) },
			}}
			secretsvc.NewReplacement(k1ToK2()).Run(ctx, d)
			require.Contains(t, logs.String(), nothingLeft)
			require.Contains(t, logs.String(), "values=2", "the config Secret and the quarantined value")
			require.Equal(t, map[string]string{liveRecord: "renewed", quarantinedAt: "value of " + quarantinedRecord}, r.opens(t, onlyK2()))
		})
	}
}

// scenario: stopped-half-way — funcd stops while the pass has moved some values: each value opens under one of the two
// keys, and the pass of the next start moves the rest.
//
// oracle: docs/design/secret/key-replacement.fizz#ChangeEnds
func TestScenarioStoppedHalfWay(t *testing.T) {
	t.Parallel()
	const values, before = 200, 40
	r := newChangeRig(t, kvmemory.New())
	old := sealerOf(t, secretsvc.ModeSealed, onlyK1())
	r.fill(t, onlyK1(), old)
	for i := range values {
		record := fmt.Sprintf(".secret/team-a/many/%03d", i)
		stored, err := old.Seal(record, []byte("v"))
		require.NoError(t, err)
		require.NoError(t, r.kv.Put(t.Context(), record, stored))
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	stopping := &stoppingKV{racingKV: racingKV{KV: r.kv}, after: before, stop: stop}
	var logs bytes.Buffer
	d := r.deps(t, k1ToK2(), &logs)
	d.KV = stopping
	first := secretsvc.NewReplacement(k1ToK2())
	first.Run(ctx, d)
	require.True(t, first.Pending(), "it did not end")
	require.NotContains(t, logs.String(), nothingLeft)
	require.Error(t, secretsvc.CheckKeys(t.Context(), r.kv, onlyK2()), "some values still need the previous key")
	require.Len(t, r.opens(t, k1ToK2()), values+3, "every value opens")

	next := secretsvc.NewReplacement(k1ToK2())
	next.Run(t.Context(), r.deps(t, k1ToK2(), &logs))
	require.False(t, next.Pending())
	require.Contains(t, logs.String(), nothingLeft)
	require.Len(t, r.opens(t, onlyK2()), values+3)
}

// stoppingKV stops the platform once it has written after values.
type stoppingKV struct {
	racingKV
	after int64
	n     atomic.Int64
	stop  func()
}

func (k *stoppingKV) PutIf(ctx context.Context, key string, v []byte, w kvstore.Write) (kvstore.Result, error) {
	if k.n.Add(1) > k.after {
		k.stop()
		return kvstore.Result{}, context.Canceled
	}
	return k.racingKV.PutIf(ctx, key, v, w)
}

// ADR-0380 Decision 4: a value that names the previous key and does not open is never rewritten. The pass moves the
// others, names it, and begins again until a workload writes the key again or deletes it. One whose frame names no key
// needs none, and holds nothing up.
func TestReplacementWaitsForAValueThatDoesNotOpen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newChangeRig(t, kvmemory.New())
	old := sealerOf(t, secretsvc.ModeSealed, onlyK1())
	r.fill(t, onlyK1(), old)
	moved, err := old.Seal(".secret/team-a/connections/other", []byte("v")) // sealed for another record
	require.NoError(t, err)
	require.NoError(t, r.kv.Put(ctx, liveRecord, moved))
	unknown := []byte{9, 9, 9}
	require.NoError(t, r.kv.Put(ctx, ".secret/team-a/connections/unknown", unknown))
	require.NoError(t, r.kv.Put(ctx, ".secret/team-a/connections/empty", nil))
	require.NoError(t, secretsvc.CheckKeys(ctx, r.kv, k1ToK2()), "none of them refuses the start")

	logs := &syncBuffer{}
	change := secretsvc.NewReplacement(k1ToK2())
	change.RetryEvery(5 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		defer close(done)
		change.Run(ctx, r.deps(t, k1ToK2(), logs))
	}()
	require.Eventually(t, func() bool { return strings.Count(logs.String(), "keep secrets.previous") > 1 }, 10*time.Second, time.Millisecond)
	require.True(t, change.Pending())
	require.Contains(t, logs.String(), liveRecord)
	require.NotContains(t, logs.String(), liveRecord+"/2", "the others are not named")
	require.NotContains(t, logs.String(), "unknown")
	kept, _, err := r.kv.Get(ctx, liveRecord)
	require.NoError(t, err)
	require.Equal(t, moved, kept, "its bytes stay")

	require.NoError(t, secretsvc.NewEntries(r.kv, sealerOf(t, secretsvc.ModeSealed, k1ToK2())).Put(ctx, ns, "connections", "lea", []byte("again")))
	<-done
	require.False(t, change.Pending())
	require.Contains(t, logs.String(), nothingLeft)
	require.NoError(t, secretsvc.CheckKeys(ctx, r.kv, onlyK2()))
	got, _, err := r.kv.Get(ctx, ".secret/team-a/connections/unknown")
	require.NoError(t, err)
	require.Equal(t, unknown, got)
}

// syncBuffer is a log that a test reads while Run writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// held is a hold that its test releases.
type held struct{ atomic.Bool }

func (h *held) Held() bool          { return h.Load() }
func (*held) ReleasedAt() time.Time { return time.Time{} }

// fullDisk refuses writes until its test frees it.
type fullDisk struct{ atomic.Bool }

func (f *fullDisk) Check(context.Context, int64) error {
	if f.Load() {
		return quota.ErrFloorReached.Errorf("test", "below the free-space floor")
	}
	return nil
}

// ADR-0380 Decision 4: a change waits for a held platform's release and for the free-space floor, and then ends.
func TestReplacementWaitsForTheHoldAndTheFloor(t *testing.T) {
	t.Parallel()
	r := newChangeRig(t, kvmemory.New())
	r.fill(t, onlyK1(), sealerOf(t, secretsvc.ModeSealed, onlyK1()))
	hold, floor, logs := &held{}, &fullDisk{}, &syncBuffer{}
	hold.Store(true)
	floor.Store(true)
	d := r.deps(t, k1ToK2(), logs)
	d.Hold, d.Floor = hold, floor
	change := secretsvc.NewReplacement(k1ToK2())
	change.RetryEvery(time.Millisecond)
	done := make(chan struct{})
	go func() {
		defer close(done)
		change.Run(t.Context(), d)
	}()
	time.Sleep(20 * time.Millisecond)
	require.Empty(t, logs.String(), "a held platform changes nothing")
	require.Error(t, secretsvc.CheckKeys(t.Context(), r.kv, onlyK2()))
	hold.Store(false)
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "free-space floor") }, 10*time.Second, time.Millisecond)
	require.True(t, change.Pending())
	floor.Store(false)
	<-done
	require.Contains(t, logs.String(), nothingLeft)
	require.Len(t, r.opens(t, onlyK2()), 3)
}

// ADR-0380 Decision 3: a start is refused while a value of a Store, quarantined or not, needs a key that the
// configuration does not name, and the message says which and what to set, and shows no value.
func TestCheckKeysNamesWhatIsMissing(t *testing.T) {
	t.Parallel()
	const value = "plaintext-marker-7f3a"
	f1 := envelope.Fingerprint(key(1))
	for name, tc := range map[string]struct {
		stored aesgcm.Keys // the keys of the server that wrote the value; none is plaintext
		start  aesgcm.Keys
		wants  []string // nothing when the start goes on
	}{
		"the same key":                     {onlyK1(), onlyK1(), nil},
		"the previous key":                 {onlyK1(), k1ToK2(), nil},
		"the previous key, swapped back":   {onlyK2(), aesgcm.Keys{Current: key(1), Previous: key(2)}, nil},
		"the previous key left out":        {onlyK1(), onlyK2(), []string{"secrets.previous.encryptionKeyFile", f1}},
		"a third key":                      {aesgcm.Keys{Current: key(3)}, k1ToK2(), []string{"secrets.previous.encryptionKeyFile", envelope.Fingerprint(key(3))}},
		"the key removed":                  {onlyK1(), aesgcm.Keys{}, []string{"secrets.encryptionKeyFile is not set", f1}},
		"another key where there was none": {onlyK1(), aesgcm.Keys{Current: key(2), PreviousNone: true}, []string{f1}},
		"plaintext, no key":                {aesgcm.Keys{}, aesgcm.Keys{}, nil},
		"plaintext, the first key":         {aesgcm.Keys{}, toK1(), nil},
		"plaintext, a key alone":           {aesgcm.Keys{}, onlyK1(), []string{"secrets.previous.none"}},
		"plaintext, a previous key":        {aesgcm.Keys{}, k1ToK2(), []string{"secrets.previous.none"}},
	} {
		mode := secretsvc.ModeSealed
		if tc.stored.Current == nil {
			mode = secretsvc.ModePlain
		}
		for at, record := range map[string]string{liveRecord: liveRecord, quarantinedAt: quarantinedRecord} {
			kv := kvmemory.New()
			stored, err := sealerOf(t, mode, tc.stored).Seal(record, []byte(value))
			require.NoError(t, err)
			require.NoError(t, kv.Put(t.Context(), at, stored))
			require.NoError(t, kv.Put(t.Context(), quarantineState, []byte("kept")))
			require.NoError(t, kv.Put(t.Context(), "team-a/a-kvstore/x", []byte("a KVStore's value has no frame")))
			err = secretsvc.CheckKeys(t.Context(), kv, tc.start)
			if tc.wants == nil {
				require.NoError(t, err, "%s at %s", name, at)
				continue
			}
			require.Equal(t, fault.Invalid, fault.KindOf(err), "%s at %s: %v", name, at, err)
			for _, want := range append(tc.wants, at) {
				require.ErrorContains(t, err, want, name)
			}
			require.NotContains(t, err.Error(), value, name)
			require.NotContains(t, err.Error(), hex.EncodeToString(key(1)), name)
		}
	}
}

// ADR-0380 Decision 5: while the key is replaced, the quarantine takes a Store's values and gives them back sealed again
// under the current key, so a copy made behind a pass that has listed its values needs no previous key. A value that does
// not open moves as it is.
//
// oracle: docs/design/secret/key-replacement.fizz#SaidIsTrue
func TestQuarantineCopiesUnderTheCurrentKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	r := newChangeRig(t, kvmemory.New())
	st := r.under(t, k1ToK2())
	reconciler := func() *secretsvc.Reconciler {
		rec, err := secretsvc.NewReconciler(secretsvc.ReconcilerDeps{Store: st, KV: r.kv.(kvsvc.PrefixManager),
			Sealer: sealerOf(t, secretsvc.ModeSealed, k1ToK2()), Now: time.Now})
		require.NoError(t, err)
		return rec
	}()
	old := sealerOf(t, secretsvc.ModeSealed, onlyK1())
	broken, err := old.Seal(".secret/team-a/elsewhere/x", []byte("v"))
	require.NoError(t, err)
	fill := func(prefix string) {
		for _, k := range []string{"lea", "max/drive"} {
			stored, err := old.Seal(".secret/team-a/gone/"+k, []byte("value of "+k))
			require.NoError(t, err)
			require.NoError(t, r.kv.Put(ctx, prefix+k, stored))
		}
		require.NoError(t, r.kv.Put(ctx, prefix+"broken", broken))
	}
	current := sealerOf(t, secretsvc.ModeSealed, onlyK2())
	check := func(prefix string) {
		t.Helper()
		for _, k := range []string{"lea", "max/drive"} {
			stored, found, err := r.kv.Get(ctx, prefix+k)
			require.NoError(t, err)
			require.True(t, found, prefix+k)
			v, err := current.Open(".secret/team-a/gone/"+k, stored)
			require.NoError(t, err, "the current key alone opens %s", prefix+k)
			require.Equal(t, "value of "+k, string(v))
		}
		stored, _, err := r.kv.Get(ctx, prefix+"broken")
		require.NoError(t, err)
		require.Equal(t, broken, stored)
	}

	fill(".secret/team-a/gone/")
	require.NoError(t, reconciler.ReclaimDeleted(ctx, time.Now()))
	entries, err := reconciler.Quarantine().List(ctx)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	keys, err := r.kv.List(ctx, ".quarantine.secret/team-a/gone/")
	require.NoError(t, err)
	kept := strings.TrimSuffix(keys[len(keys)-1], "state") + "data/"
	check(kept)

	fill(kept) // as a funcd from before the change kept them
	require.NoError(t, reconciler.Quarantine().Return(ctx, entries[0].Ref, entries[0].Since))
	check(".secret/team-a/gone/")
}

// cutKV is a KV engine whose drop of a prefix a stop cuts, once.
type cutKV struct {
	kvstore.KV
	kvstore.Conditional
	cut bool
}

func (c *cutKV) DropPrefix(prefix string) error {
	if c.cut {
		c.cut = false
		return context.Canceled
	}
	return c.KV.(kvsvc.PrefixManager).DropPrefix(prefix)
}

// ADR-0380 Decision 5: Badger keeps the versions that a write replaced, and an export carries them. Once a change from no
// key has ended, an export carries no value in plaintext, whoever sealed it again: the pass, a workload that wrote it
// during the change, or the quarantine, which writes over the copy that a move or a return left when a stop cut it.
func TestNoExportCarriesAValueOfBeforeTheChange(t *testing.T) {
	t.Parallel()
	const marker = "plaintext-marker-7f3a"
	const goneRecord = ".secret/team-a/gone/lea"
	reconciler := func(t *testing.T, r changeRig, kv kvsvc.PrefixManager, s secretsvc.Sealer) *secretsvc.Reconciler {
		rec, err := secretsvc.NewReconciler(secretsvc.ReconcilerDeps{Store: r.under(t, aesgcm.Keys{}), KV: kv, Sealer: s, Now: time.Now})
		require.NoError(t, err)
		return rec
	}
	for name, during := range map[string]func(t *testing.T, r changeRig, plain, first secretsvc.Sealer){
		"the pass": func(t *testing.T, r changeRig, plain, _ secretsvc.Sealer) {
			require.NoError(t, secretsvc.NewEntries(r.kv, plain).Put(t.Context(), ns, "connections", "lea", []byte(marker)))
		},
		"a workload's write": func(t *testing.T, r changeRig, plain, first secretsvc.Sealer) {
			require.NoError(t, secretsvc.NewEntries(r.kv, plain).Put(t.Context(), ns, "connections", "lea", []byte(marker)))
			require.NoError(t, secretsvc.NewEntries(r.kv, first).Put(t.Context(), ns, "connections", "lea", []byte("renewed")))
		},
		"a move that a stop cut": func(t *testing.T, r changeRig, plain, first secretsvc.Sealer) {
			require.NoError(t, secretsvc.NewEntries(r.kv, plain).Put(t.Context(), ns, "gone", "lea", []byte(marker)))
			cut := &cutKV{KV: r.kv, Conditional: r.kv.(kvstore.Conditional), cut: true}
			require.Error(t, reconciler(t, r, cut, plain).ReclaimDeleted(t.Context(), time.Now()))
			require.NoError(t, reconciler(t, r, cut, first).ReclaimDeleted(t.Context(), time.Now()))
		},
		"a return that a stop cut": func(t *testing.T, r changeRig, plain, first secretsvc.Sealer) {
			require.NoError(t, secretsvc.NewEntries(r.kv, plain).Put(t.Context(), ns, "gone", "lea", []byte(marker)))
			cut := &cutKV{KV: r.kv, Conditional: r.kv.(kvstore.Conditional)}
			before := reconciler(t, r, cut, plain)
			require.NoError(t, before.ReclaimDeleted(t.Context(), time.Now()))
			entries, err := before.Quarantine().List(t.Context())
			require.NoError(t, err)
			require.Len(t, entries, 1)
			cut.cut = true
			require.Error(t, before.Quarantine().Return(t.Context(), entries[0].Ref, entries[0].Since))
			require.NoError(t, reconciler(t, r, cut, first).Quarantine().Return(t.Context(), entries[0].Ref, entries[0].Since))
			stored, found, err := r.kv.Get(t.Context(), goneRecord)
			require.NoError(t, err)
			require.True(t, found)
			value, err := sealerOf(t, secretsvc.ModeSealed, onlyK1()).Open(goneRecord, stored)
			require.NoError(t, err)
			require.Equal(t, marker, string(value))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			bucket, err := gocloud.Open(ctx, "mem://")
			require.NoError(t, err)
			defer func() { _ = bucket.Close() }()
			kv, seams, err := kvbadger.OpenWithSeamsFor(t.TempDir(), bucket, kvbadger.BackupConfig{}, nil, kvbadger.CDCConfig{})
			require.NoError(t, err)
			r := newChangeRig(t, kv)
			plain, first := sealerOf(t, secretsvc.ModePlain, aesgcm.Keys{}), sealerOf(t, secretsvc.ModeSealed, toK1())
			during(t, r, plain, first)
			change := secretsvc.NewReplacement(toK1())
			change.Run(ctx, r.deps(t, toK1(), io.Discard))
			require.False(t, change.Pending())
			require.NoError(t, secretsvc.CheckKeys(ctx, kv, onlyK1()))

			_, err = seams.Backup.Ship(ctx)
			require.NoError(t, err)
			files, err := bucket.List(ctx, "kv/base/")
			require.NoError(t, err)
			require.NotEmpty(t, files)
			for _, f := range files {
				data, err := bucket.Get(ctx, f.Key)
				require.NoError(t, err)
				require.NotContains(t, string(data), marker, "%s carries a value of before the change", f.Key)
			}
		})
	}
}

// badBlock is a KV engine that cannot read one key.
type badBlock struct {
	racingKV
	key string
}

func (b *badBlock) GetEntry(ctx context.Context, key string) (kvstore.Entry, bool, error) {
	if key == b.key {
		return kvstore.Entry{}, false, fault.Internalf("test", "bad block")
	}
	return b.racingKV.GetEntry(ctx, key)
}

// ADR-0380 Decision 4: a value that the engine cannot read is named in the log, and one pass moves all the others. It
// runs on Badger, whose reads end with their context, as the memory driver's do not.
func TestReplacementGoesOnPastAValueItCannotMove(t *testing.T) {
	t.Parallel()
	const values = 100
	r := newChangeRig(t, openBadger(t, t.TempDir()))
	old := sealerOf(t, secretsvc.ModeSealed, onlyK1())
	r.fill(t, onlyK1(), old)
	for i := range values {
		record := fmt.Sprintf(".secret/team-a/many/%03d", i)
		stored, err := old.Seal(record, []byte("v"))
		require.NoError(t, err)
		require.NoError(t, r.kv.Put(t.Context(), record, stored))
	}
	const bad = ".secret/team-a/many/000"
	logs := &syncBuffer{}
	d := r.deps(t, k1ToK2(), logs)
	d.KV = &badBlock{racingKV: racingKV{KV: r.kv}, key: bad}
	ctx, stop := context.WithCancel(t.Context())
	change := secretsvc.NewReplacement(k1ToK2())
	done := make(chan struct{})
	go func() {
		defer close(done)
		change.Run(ctx, d) // the next pass is a minute away
	}()
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "keep secrets.previous") }, 10*time.Second, time.Millisecond)
	stop()
	<-done
	require.True(t, change.Pending())
	require.Contains(t, logs.String(), "1 value(s)")
	require.Contains(t, logs.String(), bad)
	require.Contains(t, logs.String(), "bad block")
	require.NoError(t, r.kv.Delete(t.Context(), bad))
	require.Len(t, r.opens(t, onlyK2()), values-1+3, "every other value moved")
}

// brokenOnce is a metastore whose first pass over its Secrets fails.
type brokenOnce struct {
	store.KeyReplacer
	calls atomic.Int64
}

func (b *brokenOnce) Reseal(ctx context.Context, kind v1.Kind) (int, error) {
	if b.calls.Add(1) == 1 {
		return 0, fault.Internalf("test", "bad block")
	}
	return b.KeyReplacer.Reseal(ctx, kind)
}

// ADR-0380 Decision 4: while a config Secret could not move, the change goes on and its log says so, though every value
// of a Store has moved.
func TestReplacementWaitsForTheMetastore(t *testing.T) {
	t.Parallel()
	r := newChangeRig(t, kvmemory.New())
	r.fill(t, onlyK1(), sealerOf(t, secretsvc.ModeSealed, onlyK1()))
	logs := &syncBuffer{}
	d := r.deps(t, k1ToK2(), logs)
	broken := &brokenOnce{KeyReplacer: d.Metastore}
	d.Metastore = broken
	ctx, stop := context.WithCancel(t.Context())
	change := secretsvc.NewReplacement(k1ToK2())
	done := make(chan struct{})
	go func() {
		defer close(done)
		change.Run(ctx, d) // the next pass is a minute away
	}()
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "keep secrets.previous") }, 10*time.Second, time.Millisecond)
	stop()
	<-done
	require.True(t, change.Pending())
	require.Contains(t, logs.String(), "bad block")
	require.NotContains(t, logs.String(), nothingLeft)
	require.NoError(t, secretsvc.CheckKeys(t.Context(), r.kv, onlyK2()), "the Stores' values moved")

	change.Run(t.Context(), d)
	require.False(t, change.Pending())
	require.Contains(t, logs.String(), nothingLeft)
	require.Len(t, r.opens(t, onlyK2()), 3)
}
