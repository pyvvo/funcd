//go:build e2e

package funcd_test

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	kvmemory "github.com/pyvvo/funcd/internal/kvstore/memory"
	"github.com/pyvvo/funcd/internal/platform/hold"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/internal/store"
	"github.com/pyvvo/funcd/internal/store/memory"
	"github.com/pyvvo/funcd/pkg/funcd"
)

// scenario: key-replaced-while-serving — App hub's Store and its config Secret are under key K1, and so is a quarantined
// Store. The platform starts with K2 and K1 as the previous key: every read and write answers as before, while no value
// has moved and once they all have; no Secret gets a new resourceVersion, and each worker stays. Once nothing needs K1,
// a start without it opens every value.
//
// The platform is held at first, so the change waits while the calls run.
func TestScenarioKeyReplacedWhileServing(t *testing.T) {
	t.Parallel()
	const users = 20
	const quarantined, quarantinedRecord = ".quarantine.secret/default/old/20261227T000000.000Z/data/max", ".secret/default/old/max"
	meta, kv := memory.New(), kvmemory.New() // they outlive each platform, as the files of a server do
	k1, k2 := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	start := func(keys aesgcm.Keys, opts ...funcd.Option) (*gcEnv, *secretsvc.Replacement) {
		ring, err := aesgcm.NewKeyring(keys)
		require.NoError(t, err)
		change := secretsvc.NewReplacement(keys)
		return startGC(t, append(opts, funcd.WithStore(store.New(meta, store.WithEncryptor([]v1.Kind{v1.KindSecret}, ring))), funcd.WithKVStore(kv),
			funcd.WithSecretStores(secretsvc.ModeSealed, keys), funcd.WithSecretsReplacement(change))...), change
	}
	entry := func(i int) string { return fmt.Sprintf("user-%d/drive", i) }
	token := func(e *gcEnv, key string) string { return e.secretValue(t, "sync", secretOp{Op: "get", Key: key}) }
	versions := func(e *gcEnv) []string {
		return []string{e.object(t, v1.KindSecret, "bank-api").GetObjectMeta().ResourceVersion, e.object(t, v1.KindSecret, "connections").GetObjectMeta().ResourceVersion}
	}
	pids := func(e *gcEnv) []string {
		return []string{e.secretValue(t, "connect", secretOp{Op: "pid"}), e.secretValue(t, "sync", secretOp{Op: "pid"})}
	}

	e, change := start(aesgcm.Keys{Current: k1})
	require.False(t, change.Pending(), "one key describes no change")
	e.apply(t, bankAPI())
	writeStep(t, e.src, "hub", secretsHandler)
	e.apply(t, hubApp("1.0.0", pushStepImage(t, e.layout, e.src, "hub")))
	e.waitApp(t, "hub", v1.ConditionTrue, "", appWithin)
	for i := range users {
		require.Equal(t, secretAnswer{}, e.secretCall(t, "connect", secretOp{Op: "put", Key: entry(i), Value: fmt.Sprintf("token-%d", i)}))
	}
	old, err := secretsvc.NewSealer(secretsvc.ModeSealed, aesgcm.Keys{Current: k1})
	require.NoError(t, err)
	stored, err := old.Seal(quarantinedRecord, []byte("kept"))
	require.NoError(t, err)
	require.NoError(t, kv.Put(t.Context(), quarantined, stored))
	before := versions(e)
	e.stop()

	dir := t.TempDir()
	require.NoError(t, hold.Write(dir, hold.Marker{Reason: "restore", Since: v1.NewTimestamp(time.Now())}))
	held, err := hold.Open(dir)
	require.NoError(t, err)
	e, change = start(aesgcm.Keys{Current: k2, Previous: k1}, funcd.WithHold(held))
	e.waitApp(t, "hub", v1.ConditionTrue, "", appWithin)
	workers := pids(e)
	require.True(t, change.Pending())
	require.Error(t, secretsvc.CheckKeys(t.Context(), kv, aesgcm.Keys{Current: k2}), "no value has moved")
	require.Equal(t, "k1", e.secretValue(t, "sync", secretOp{Op: "any", Key: "API_KEY"}))
	for i := range users {
		require.Equal(t, fmt.Sprintf("token-%d", i), token(e, entry(i)))
	}
	require.Equal(t, secretAnswer{}, e.secretCall(t, "connect", secretOp{Op: "put", Key: entry(0), Value: "renewed"}))
	require.Equal(t, secretAnswer{}, e.secretCall(t, "connect", secretOp{Op: "put", Key: "new", Value: "first"}))
	require.Equal(t, secretAnswer{}, e.secretCall(t, "connect", secretOp{Op: "del", Key: entry(1)}))

	answers := func(e *gcEnv) {
		t.Helper()
		require.Equal(t, "k1", e.secretValue(t, "sync", secretOp{Op: "any", Key: "API_KEY"}))
		require.Equal(t, "renewed", token(e, entry(0)))
		require.Equal(t, "first", token(e, "new"))
		require.Nil(t, e.secretCall(t, "sync", secretOp{Op: "get", Key: entry(1)}).Value)
		for i := 2; i < users; i++ {
			require.Equal(t, fmt.Sprintf("token-%d", i), token(e, entry(i)))
		}
		require.Len(t, e.secretCall(t, "sync", secretOp{Op: "list"}).Keys, users)
	}
	answers(e)
	require.True(t, change.Pending(), "a held platform moves nothing")
	require.NoError(t, held.Release(time.Now()))
	require.Eventually(t, func() bool { return !change.Pending() }, 20*time.Second, 10*time.Millisecond)
	answers(e)
	require.Equal(t, before, versions(e), "no Secret changed")
	require.Equal(t, workers, pids(e), "no worker was replaced")
	e.stop()

	require.NoError(t, secretsvc.CheckKeys(t.Context(), kv, aesgcm.Keys{Current: k2}))
	e, _ = start(aesgcm.Keys{Current: k2})
	e.waitApp(t, "hub", v1.ConditionTrue, "", appWithin)
	answers(e)
	current, err := secretsvc.NewSealer(secretsvc.ModeSealed, aesgcm.Keys{Current: k2})
	require.NoError(t, err)
	stored, _, err = kv.Get(t.Context(), quarantined)
	require.NoError(t, err)
	value, err := current.Open(quarantinedRecord, stored)
	require.NoError(t, err)
	require.Equal(t, "kept", string(value))
}
