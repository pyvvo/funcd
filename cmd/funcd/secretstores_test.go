package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	"github.com/pyvvo/funcd/internal/platform/config"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/pkg/funcd"
)

// ADR-0379 Decision 5, a row per line of its table: how a server keeps the values of Stores follows storage.mode, then
// kvstore.engine, then the Secrets key, then the opt-in, which warns only where it has an effect.
func TestSecretStoreModeOfAConfig(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte("k"), 32)
	for name, tc := range map[string]struct {
		mode, engine string
		key          []byte
		allow        bool
		want         secretsvc.Mode
		warns        bool
	}{
		"memory storage":             {"memory", "badger", key, true, secretsvc.ModeMemory, false},
		"KV in memory":               {"file", "memory", key, true, secretsvc.ModeKVInMemory, false},
		"KV in memory, the default":  {"file", "", nil, false, secretsvc.ModeKVInMemory, false},
		"on disk with a key":         {"file", "badger", key, false, secretsvc.ModeSealed, false},
		"on disk, a key and opt-in":  {"file", "badger", key, true, secretsvc.ModeSealed, false},
		"on disk, opt-in and no key": {"file", "badger", nil, true, secretsvc.ModePlain, true},
		"on disk, neither":           {"file", "badger", nil, false, secretsvc.ModeNoKey, false},
	} {
		var cfg config.Config
		cfg.Storage.Mode, cfg.Kvstore.Engine, cfg.Secrets.AllowUnencryptedStores = tc.mode, tc.engine, tc.allow
		if tc.key != nil {
			cfg.Secrets.EncryptionKeyFile = "/etc/funcd/secret.key"
		}
		var logs bytes.Buffer
		mode, got := secretStoreMode(cfg, tc.key, slog.New(slog.NewTextHandler(&logs, nil)))
		require.Equal(t, tc.want, mode, name)
		require.Equal(t, tc.want == secretsvc.ModeSealed, got != nil, "%s: a key goes with sealed values only", name)
		require.Equal(t, tc.warns, logs.Len() > 0, "%s: %s", name, logs.String())
		_, err := funcd.New(funcd.InMemory(), funcd.WithSecretStores(mode, got))
		require.NoError(t, err, name)
	}
}

// ADR-0379 Decision 5: an unsealed KV backup is refused while the KV data may hold a Store's values in plaintext: by the
// opt-in alone, and, once the opt-in is gone, by the values it left, in a Store or in the quarantine. A server that
// holds none, or has a key, or seals its backup, starts.
func TestUnsealedKVBackupOfPlainStores(t *testing.T) {
	t.Parallel()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := func(cfg config.Config, key []byte) error {
		kv, _, closeKV, err := buildKVStore(context.Background(), cfg, nil, quiet, kvBackupDeps{secretsKey: key})
		if err == nil {
			require.NoError(t, kv.(io.Closer).Close())
			require.NoError(t, closeKV())
		}
		return err
	}
	put := func(cfg config.Config, record string) {
		cfg.Kvstore.Backup.Enabled = false
		kv, _, _, err := buildKVStore(context.Background(), cfg, nil, quiet, kvBackupDeps{})
		require.NoError(t, err)
		require.NoError(t, kv.Put(context.Background(), record, []byte("\x00v")))
		require.NoError(t, kv.(io.Closer).Close())
	}
	require.NoError(t, start(kvTargetCfg(t), nil), "no Store took a value")

	allowed := kvTargetCfg(t)
	allowed.Secrets.AllowUnencryptedStores = true
	err := start(allowed, nil)
	require.Equal(t, fault.Invalid, fault.KindOf(err), "%v", err)
	require.ErrorContains(t, err, "kvstore.backup.encryption.none")

	for _, record := range []string{".secret/default/connections/a", ".quarantine.secret/default/connections/20261227T000000.000Z/data/a"} {
		left := kvTargetCfg(t)
		put(left, record)
		err := start(left, nil)
		require.Equal(t, fault.Invalid, fault.KindOf(err), "%s: %v", record, err)
		require.ErrorContains(t, err, "in plaintext")
		keyed := left
		keyed.Secrets.EncryptionKeyFile = "/etc/funcd/secret.key"
		require.NoError(t, start(keyed, bytes.Repeat([]byte("k"), 32)), "with a key every value is sealed")
	}
}
