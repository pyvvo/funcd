package secret_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	"github.com/pyvvo/funcd/internal/kvstore"
	kvbadger "github.com/pyvvo/funcd/internal/kvstore/badger"
	kvmemory "github.com/pyvvo/funcd/internal/kvstore/memory"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
)

// key is a 32-byte Secrets key of one repeated byte.
func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func sealer(t *testing.T, mode secretsvc.Mode) secretsvc.Sealer {
	t.Helper()
	return sealerOf(t, mode, aesgcm.Keys{Current: key('k')})
}

func sealerOf(t *testing.T, mode secretsvc.Mode, keys aesgcm.Keys) secretsvc.Sealer {
	t.Helper()
	s, err := secretsvc.NewSealer(mode, keys)
	require.NoError(t, err)
	return s
}

func openBadger(t *testing.T, dir string) kvstore.KV {
	t.Helper()
	kv, err := kvbadger.Open(dir)
	require.NoError(t, err)
	return kv
}

// Entries behaves alike over both drivers: opaque keys, a prefix list, one Store's keys apart from another's and from
// another namespace's, and a missing key found false.
func TestEntriesOverEachDriver(t *testing.T) {
	t.Parallel()
	for name, kv := range map[string]kvstore.KV{"memory": kvmemory.New(), "badger": openBadger(t, t.TempDir())} {
		t.Run(name, func(t *testing.T) {
			if c, ok := kv.(io.Closer); ok {
				defer func() { require.NoError(t, c.Close()) }()
			}
			ctx := context.Background()
			e := secretsvc.NewEntries(kv, sealer(t, secretsvc.ModeSealed))
			for _, k := range []string{"lea/drive/s42", "a//b", "..", "é ü", "API_KEY"} {
				require.NoError(t, e.Put(ctx, ns, "hub", k, []byte("v:"+k)), k)
				v, found, err := e.Get(ctx, ns, "hub", k)
				require.NoError(t, err, k)
				require.True(t, found, k)
				require.Equal(t, "v:"+k, string(v))
			}
			require.NoError(t, e.Put(ctx, ns, "hub2", "other", []byte("v")))
			require.NoError(t, e.Put(ctx, "team-b", "hub", "other", []byte("v")))
			keys, err := e.List(ctx, ns, "hub", "")
			require.NoError(t, err)
			require.Equal(t, []string{"..", "API_KEY", "a//b", "lea/drive/s42", "é ü"}, keys)
			keys, err = e.List(ctx, ns, "hub", "lea/")
			require.NoError(t, err)
			require.Equal(t, []string{"lea/drive/s42"}, keys)

			env, err := e.Env(ctx, ns, "hub")
			require.NoError(t, err)
			require.Equal(t, map[string][]byte{"API_KEY": []byte("v:API_KEY")}, env, "only a key named like a variable")

			require.NoError(t, e.Delete(ctx, ns, "hub", "API_KEY"))
			require.NoError(t, e.Delete(ctx, ns, "hub", "API_KEY"))
			_, found, err := e.Get(ctx, ns, "hub", "API_KEY")
			require.NoError(t, err)
			require.False(t, found)
			has, err := e.Has(ctx, ns, "hub", "..")
			require.NoError(t, err)
			require.True(t, has)
		})
	}
}

// failingKV is a KV engine whose reads fail as Badger's do on a broken disk.
type failingKV struct{ kvstore.KV }

func (failingKV) Get(context.Context, string) ([]byte, bool, error) {
	return nil, false, fault.Internalf("test", "disk gone")
}

func (failingKV) List(context.Context, string) ([]string, error) {
	return nil, fault.Internalf("test", "disk gone")
}

// ADR-0379 Decision 11: what a reader asks before it starts an engine, a key's presence and the environment, fails as
// Unavailable when the KV engine does not read, so an engine that runs keeps what it has.
func TestEntriesOfAFailingEngineAreUnavailable(t *testing.T) {
	t.Parallel()
	e := secretsvc.NewEntries(failingKV{kvmemory.New()}, sealer(t, secretsvc.ModeSealed))
	_, err := e.Has(t.Context(), ns, "hub", "API_KEY")
	require.Equal(t, fault.Unavailable, fault.KindOf(err), "%v", err)
	_, err = e.Env(t.Context(), ns, "hub")
	require.Equal(t, fault.Unavailable, fault.KindOf(err), "%v", err)
}

// scenario: values-are-sealed-on-disk — no file of the KV engine holds a value once a Secrets key is set (ADR-0379
// Decision 4), and with the opt-in instead, one does: the test would see it.
func TestScenarioValuesAreSealedOnDisk(t *testing.T) {
	t.Parallel()
	const value = "plaintext-marker-7f3a"
	onDisk := func(mode secretsvc.Mode) bool {
		dir := t.TempDir()
		kv := openBadger(t, dir)
		require.NoError(t, secretsvc.NewEntries(kv, sealer(t, mode)).Put(t.Context(), ns, "connections", "lea", []byte(value)))
		require.NoError(t, kv.(io.Closer).Close())
		found := false
		require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(path)
			found = found || bytes.Contains(b, []byte(value))
			return err
		}))
		return found
	}
	require.False(t, onDisk(secretsvc.ModeSealed))
	require.True(t, onDisk(secretsvc.ModePlain))
}

// A sealed value opens only where it was put, with the key it was sealed with, unchanged; a server with a key opens no
// plain value, and one without opens no sealed one. Each failure is Internal and shows no value (ADR-0379 Decision 4).
func TestSealerOpensOnlyItsOwn(t *testing.T) {
	t.Parallel()
	const record, value = ".secret/team-a/connections/lea", "t0p"
	sealed := sealer(t, secretsvc.ModeSealed)
	stored, err := sealed.Seal(record, []byte(value))
	require.NoError(t, err)
	require.Len(t, stored, len(value)+37, "the overhead the ADR states")
	require.Equal(t, byte(1), stored[0])
	require.NotContains(t, string(stored), value)
	got, err := sealed.Open(record, stored)
	require.NoError(t, err)
	require.Equal(t, value, string(got))

	other := sealerOf(t, secretsvc.ModeSealed, aesgcm.Keys{Current: key('x')})
	changed := bytes.Clone(stored)
	changed[len(changed)-1] ^= 1
	plain, err := sealer(t, secretsvc.ModePlain).Seal(record, []byte(value))
	require.NoError(t, err)
	require.Equal(t, "\x00"+value, string(plain))
	for name, tc := range map[string]struct {
		s      secretsvc.Sealer
		record string
		stored []byte
		want   string
	}{
		"moved to another key":   {sealed, ".secret/team-a/connections/max", stored, "changed or moved"},
		"moved to another Store": {sealed, ".secret/team-b/connections/lea", stored, "changed or moved"},
		"another Secrets key":    {other, record, stored, "another Secrets key"},
		"a changed byte":         {sealed, record, changed, "changed or moved"},
		"plain, with a key":      {sealed, record, plain, "in plaintext"},
		"sealed, with no key":    {sealer(t, secretsvc.ModePlain), record, stored, "no Secrets key"},
		"cut":                    {sealed, record, stored[:5], "names no key"},
		"empty":                  {sealed, record, nil, "names no key"},
		"unknown frame":          {sealed, record, []byte{9, 9}, "names no key"},
	} {
		_, err := tc.s.Open(tc.record, tc.stored)
		require.Equal(t, fault.Internal, fault.KindOf(err), "%s: %v", name, err)
		require.ErrorContains(t, err, tc.want, name)
		require.NotContains(t, err.Error(), value, name)
	}
}

// Every mode but the two that take no value keeps one; those two refuse it with their reason, and still open what an
// earlier opt-in left, for a Backup (ADR-0379 Decisions 5 and 10). ModeSealed alone needs a key, of 32 bytes.
func TestSealerModes(t *testing.T) {
	t.Parallel()
	for mode, reason := range map[secretsvc.Mode]string{secretsvc.ModeNoKey: "EncryptionKeyMissing", secretsvc.ModeKVInMemory: "KVInMemory",
		secretsvc.ModeSealed: "", secretsvc.ModePlain: "", secretsvc.ModeMemory: ""} {
		s := sealer(t, mode)
		_, err := s.Seal("r", []byte("v"))
		if reason == "" {
			require.NoError(t, err)
			require.NoError(t, s.Ready("test"))
			continue
		}
		require.Equal(t, fault.Unavailable, fault.KindOf(err), "%v", err)
		require.ErrorContains(t, err, reason)
		got, err := s.Open("r", []byte("\x00v"))
		require.NoError(t, err)
		require.Equal(t, "v", string(got))
	}
	for name, keys := range map[string]aesgcm.Keys{
		"no key":                   {},
		"a short key":              {Current: []byte("short")},
		"a short previous key":     {Current: key('k'), Previous: []byte("short")},
		"the same key twice":       {Current: key('k'), Previous: key('k')},
		"a previous key, and none": {Current: key('k'), Previous: key('x'), PreviousNone: true},
	} {
		_, err := secretsvc.NewSealer(secretsvc.ModeSealed, keys)
		require.Equal(t, fault.Invalid, fault.KindOf(err), "%s: %v", name, err)
	}
	stored, err := sealer(t, secretsvc.ModePlain).Seal("r", []byte("v"))
	require.NoError(t, err)
	require.Equal(t, "\x00v", string(stored), "a key changes nothing outside ModeSealed")
}
