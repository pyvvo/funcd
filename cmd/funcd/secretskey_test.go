package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/backup/envelope"
	"github.com/pyvvo/funcd/internal/blob/gocloud"
	"github.com/pyvvo/funcd/internal/kvstore"
	kvbadger "github.com/pyvvo/funcd/internal/kvstore/badger"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/internal/store"
	badgerstore "github.com/pyvvo/funcd/internal/store/badger"
	"github.com/pyvvo/funcd/pkg/sdk"
)

// The tests of a change of the Secrets key start one node several times, so they run serially (#1149, #1178).

const (
	kvOnDisk = "kvstore:\n  engine: badger\n"
	// changeEnded is what funcd logs once nothing needs the previous key (ADR-0380 Decision 4).
	changeEnded  = "nothing needs the previous key"
	changeWithin = 30 * time.Second
)

// keyNode is a node whose operator rewrites funcdconfig.yaml between starts.
type keyNode struct {
	*node
	base, keyDir string
	ended        int
}

func newKeyNode(t *testing.T) *keyNode {
	t.Helper()
	n := &keyNode{node: newNode(t, nil, ""), keyDir: t.TempDir()}
	cfg, err := os.ReadFile(n.cfgPath)
	require.NoError(t, err)
	n.base = strings.Replace(string(cfg), "level: warn", "level: info", 1)
	return n
}

func (n *keyNode) configure(t *testing.T, extra string) {
	t.Helper()
	require.NoError(t, os.WriteFile(n.cfgPath, []byte(n.base+extra), 0o600))
}

func secretsKeyOf(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

// secrets is the secrets block of a node whose key is the one of byte current, 0 for none, with previous below it.
func (n *keyNode) secrets(t *testing.T, current byte, previous string) string {
	t.Helper()
	return fmt.Sprintf("secrets:\n  encryptionKeyFile: %q\n%s", n.keyFile(t, current), previous)
}

func (n *keyNode) previous(t *testing.T, b byte) string {
	t.Helper()
	return fmt.Sprintf("  previous:\n    encryptionKeyFile: %q\n", n.keyFile(t, b))
}

const previousNone = "  previous:\n    none: true\n"

func (n *keyNode) keyFile(t *testing.T, b byte) string {
	t.Helper()
	p := filepath.Join(n.keyDir, fmt.Sprintf("secrets-%d.key", b))
	require.NoError(t, os.WriteFile(p, secretsKeyOf(b), 0o600))
	return p
}

// refused starts the node, which must not serve, and returns why.
func (n *keyNode) refused(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), changeWithin)
	defer cancel()
	err := serve(ctx, n.cfgPath, nil, &n.logs)
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "the start was refused, not cut")
	return err
}

// waitEnded waits until the running node has said once more that nothing needs the previous key.
func (n *keyNode) waitEnded(t *testing.T) {
	t.Helper()
	n.ended++
	require.Eventually(t, func() bool { return strings.Count(n.logs.String(), changeEnded) >= n.ended }, changeWithin, 20*time.Millisecond, "%s", &n.logs)
}

// withKV runs fn on the stopped node's KV data, through the entries that a server in mode with keys keeps.
func (n *keyNode) withKV(t *testing.T, mode secretsvc.Mode, keys aesgcm.Keys, fn func(raw kvstore.KV, e secretsvc.Entries)) {
	t.Helper()
	kv, err := kvbadger.Open(filepath.Join(n.dataDir, "kv"))
	require.NoError(t, err)
	defer func() { require.NoError(t, kv.(io.Closer).Close()) }()
	sealer, err := secretsvc.NewSealer(mode, keys)
	require.NoError(t, err)
	fn(kv, secretsvc.NewEntries(kv, sealer))
}

// put has the workloads of a server in mode with keys put values into Store connections, while the node is stopped.
func (n *keyNode) put(t *testing.T, mode secretsvc.Mode, keys aesgcm.Keys, values map[string]string) {
	t.Helper()
	n.withKV(t, mode, keys, func(_ kvstore.KV, e secretsvc.Entries) {
		for k, v := range values {
			require.NoError(t, e.Put(t.Context(), "team", "connections", k, []byte(v)))
		}
	})
}

// opens requires the stopped node's Secrets, config Secret api and Store connections, to open under key alone.
func (n *keyNode) opens(t *testing.T, key byte, api string, values map[string]string) {
	t.Helper()
	enc, err := aesgcm.NewAESEncryptor(secretsKeyOf(key))
	require.NoError(t, err)
	eng, err := badgerstore.Open(filepath.Join(n.dataDir, "store"))
	require.NoError(t, err)
	st := store.New(eng, store.WithEncryptor([]v1.Kind{v1.KindSecret}, enc))
	obj, err := st.Get(t.Context(), v1.KindSecret.GVK(), "team", "api")
	require.NoError(t, err)
	require.Equal(t, api, string(obj.(*v1.Secret).Spec.Data["token"]))
	require.NoError(t, st.Close())
	if values == nil {
		return
	}
	n.withKV(t, secretsvc.ModeSealed, aesgcm.Keys{Current: secretsKeyOf(key)}, func(_ kvstore.KV, e secretsvc.Entries) {
		keys, err := e.List(t.Context(), "team", "connections", "")
		require.NoError(t, err)
		require.Len(t, keys, len(values))
		for k, want := range values {
			got, found, err := e.Get(t.Context(), "team", "connections", k)
			require.NoError(t, err)
			require.True(t, found, k)
			require.Equal(t, want, string(got))
		}
	})
}

func applyAll(t *testing.T, c *sdk.Client, objs ...v1.Object) {
	t.Helper()
	for _, o := range objs {
		_, err := c.Apply(t.Context(), o)
		require.NoError(t, err)
	}
}

func teamSecrets(api string) []v1.Object {
	return []v1.Object{&v1.Namespace{TypeMeta: tmeta(v1.KindNamespace), ObjectMeta: v1.ObjectMeta{Name: "team"}},
		&v1.ResourceGroup{TypeMeta: tmeta(v1.KindResourceGroup), ObjectMeta: om("rg")}, genSecret("api", api),
		&v1.Secret{TypeMeta: tmeta(v1.KindSecret), ObjectMeta: om("connections"), Spec: v1.SecretSpec{Type: v1.SecretTypeStore}}}
}

// seeded is a stopped node that has served with extra as its configuration, holding config Secret api and Store
// connections with values, kept in mode with keys.
func seeded(t *testing.T, extra func(n *keyNode) string, mode secretsvc.Mode, keys aesgcm.Keys, values map[string]string) *keyNode {
	t.Helper()
	n := newKeyNode(t)
	n.configure(t, extra(n))
	c, stop := n.start(t)
	applyAll(t, c, teamSecrets("hunter2")...)
	stop()
	n.put(t, mode, keys, values)
	return n
}

// scenario: first-key — a server kept its config Secrets and its Store in plaintext, and starts with key K1 and
// secrets.previous.none: every value moves under K1, and the Store loses its Encrypted=False condition. K1 without
// secrets.previous.none is refused, naming it.
func TestScenarioFirstKey(t *testing.T) {
	values := map[string]string{"lea/drive": "token-1", "max/drive": "token-2"}
	n := seeded(t, func(*keyNode) string { return kvOnDisk + "secrets:\n  allowUnencryptedStores: true\n" }, secretsvc.ModePlain, aesgcm.Keys{}, values)
	encrypted := func(c *sdk.Client) bool {
		obj, err := c.Get(t.Context(), v1.KindSecret, "team", "connections")
		require.NoError(t, err)
		_, plain := obj.(*v1.Secret).Status.Conditions.Get("Encrypted")
		return obj.(*v1.Secret).Status.Phase == v1.PhaseReady && !plain
	}

	n.configure(t, kvOnDisk+n.secrets(t, 1, ""))
	require.ErrorContains(t, n.refused(t), "secrets.previous.none")

	n.configure(t, kvOnDisk+n.secrets(t, 1, previousNone))
	c, stop := n.start(t)
	n.waitEnded(t)
	require.Eventually(t, func() bool { return encrypted(c) }, changeWithin, 20*time.Millisecond)
	stop()
	n.opens(t, 1, "hunter2", values)

	n.configure(t, kvOnDisk+n.secrets(t, 1, ""))
	_, stop = n.start(t)
	stop()
	require.NotContains(t, n.logs.String(), "token-1")
	require.NotContains(t, n.logs.String(), "hunter2")
}

// scenario: previous-key-left-out-too-early — a start with K2 alone is refused while the values need K1, a config
// Secret's in the metastore or a Store's in the KV engine, which is restored on its own: the message says what to set,
// and names the key of a Store's value. Once K1 is back, the change goes on, and then K2 alone starts.
//
// oracle: docs/design/secret/key-replacement.fizz#ServedValuesOpen
func TestScenarioPreviousKeyLeftOutTooEarly(t *testing.T) {
	k1 := aesgcm.Keys{Current: secretsKeyOf(1)}
	values := map[string]string{"lea/drive": "token-1"}
	n := seeded(t, func(n *keyNode) string { return kvOnDisk + n.secrets(t, 1, "") }, secretsvc.ModeSealed, k1, values)
	alone, both := kvOnDisk+n.secrets(t, 2, ""), kvOnDisk+n.secrets(t, 2, n.previous(t, 1))

	n.configure(t, alone)
	require.ErrorContains(t, n.refused(t), "secrets.previous.encryptionKeyFile", "the metastore's")
	n.configure(t, both)
	_, stop := n.start(t)
	n.waitEnded(t)
	stop()
	n.opens(t, 2, "hunter2", values)

	n.put(t, secretsvc.ModeSealed, k1, map[string]string{"restored/drive": "token-2"})
	values["restored/drive"] = "token-2"
	n.configure(t, alone)
	err := n.refused(t)
	require.ErrorContains(t, err, "secrets.previous.encryptionKeyFile", "the KV engine's")
	require.ErrorContains(t, err, envelope.Fingerprint(secretsKeyOf(1)))
	require.ErrorContains(t, err, "connections/restored/drive")
	require.NotContains(t, err.Error(), "token-2")

	n.configure(t, both)
	_, stop = n.start(t)
	n.waitEnded(t)
	stop()
	n.configure(t, alone)
	_, stop = n.start(t)
	stop()
	n.opens(t, 2, "hunter2", values)
}

// unsealedBackups is a platform backup and a KV backup to target, both unsealed, at a pace a test can wait for.
func unsealedBackups(target string) string {
	return "backup:\n  target: \"" + gocloud.FileURL(target) + "\"\n  interval: 300ms\n  retryInterval: 100ms\n  encryption:\n    none: true\n" +
		"  objectives:\n    rpo: 1h\nkvstore:\n  engine: badger\n  backup:\n    enabled: true\n    interval: 100ms\n"
}

// listed returns the generations and the KV points, oldest first, that `funcd restore list` shows with keys in its SECRETS
// KEY column and can restore.
func (n *keyNode) listed(t *testing.T, target, keys string) (generations, points []string) {
	t.Helper()
	out, err := n.restore("list", "--from", gocloud.FileURL(target))
	require.NoError(t, err)
	platform, kv, _ := strings.Cut(out, "\nKV POINT ")
	rows := func(section, state string) (out []string) {
		for line := range strings.Lines(section) {
			if f := strings.Fields(line); len(f) == 6 && f[4] == keys && f[5] == state {
				out = append(out, f[0])
			}
		}
		return out
	}
	return rows(platform, "complete"), rows(kv, "restorable")
}

// scenario: backup-names-both-keys — a generation and a KV point written while K2 replaces K1 name both keys, and a
// restore with K2 alone is refused, naming K1; those written once the change ended name K2 alone, and restore with it.
//
// A value that does not open keeps the first start's change from ending, so its backups are surely from within it.
//
// oracle: docs/design/secret/key-replacement.fizz#BackupNamesItsKeys
func TestScenarioBackupNamesBothKeys(t *testing.T) {
	k1 := aesgcm.Keys{Current: secretsKeyOf(1)}
	values := map[string]string{"lea/drive": "token-1"}
	n := seeded(t, func(n *keyNode) string { return kvOnDisk + n.secrets(t, 1, "") }, secretsvc.ModeSealed, k1, values)
	const broken = ".secret/team/connections/broken"
	n.withKV(t, secretsvc.ModeSealed, k1, func(raw kvstore.KV, _ secretsvc.Entries) {
		sealer, err := secretsvc.NewSealer(secretsvc.ModeSealed, k1)
		require.NoError(t, err)
		moved, err := sealer.Seal(".secret/team/connections/elsewhere", []byte("v"))
		require.NoError(t, err)
		require.NoError(t, raw.Put(t.Context(), broken, moved))
	})
	target := t.TempDir()
	n.configure(t, unsealedBackups(target)+n.secrets(t, 2, n.previous(t, 1)))
	f1, f2 := envelope.Fingerprint(secretsKeyOf(1)), envelope.Fingerprint(secretsKeyOf(2))
	first := func(keys string) (generation, point string) {
		t.Helper()
		require.Eventually(t, func() bool {
			gens, points := n.listed(t, target, keys)
			if len(gens) == 0 || len(points) == 0 {
				return false
			}
			generation, point = gens[len(gens)-1], points[len(points)-1]
			return true
		}, changeWithin, 100*time.Millisecond, "a generation and a KV point that name %s", keys)
		return generation, point
	}

	_, stop := n.start(t)
	require.Eventually(t, func() bool { return strings.Contains(n.logs.String(), "keep secrets.previous") }, changeWithin, 20*time.Millisecond)
	require.Contains(t, n.logs.String(), broken)
	during, duringKV := first(f2 + "," + f1)
	stop()
	require.NotContains(t, n.logs.String(), changeEnded)

	n.withKV(t, secretsvc.ModeSealed, k1, func(raw kvstore.KV, _ secretsvc.Entries) {
		require.NoError(t, raw.Delete(t.Context(), broken))
	})
	_, stop = n.start(t)
	n.waitEnded(t)
	after, afterKV := first(f2)
	stop()

	from := gocloud.FileURL(target)
	for _, tc := range []struct {
		name, generation, point, previous string
		missing                           string
	}{
		{"from within the change, K1 left out", during, duringKV, "", f1},
		{"from within the change", during, duringKV, n.previous(t, 1), ""},
		{"from after the change", after, afterKV, "", ""},
	} {
		m := newKeyNode(t)
		m.configure(t, kvOnDisk+m.secrets(t, 2, tc.previous))
		_, err := m.restore("run", tc.generation, "--from", from, "--new-master-secret")
		_, kverr := m.restore("kv", tc.point, "--from", from)
		if tc.missing != "" {
			require.ErrorContains(t, err, tc.missing, tc.name)
			require.ErrorContains(t, kverr, tc.missing, tc.name)
			requireNoData(t, m.dataDir)
			continue
		}
		require.NoError(t, err, tc.name)
		require.NoError(t, kverr, tc.name)
		_, stop := m.start(t)
		stop()
	}
}

// requireNoData fails when a refused restore left a store behind.
func requireNoData(t *testing.T, dataDir string) {
	t.Helper()
	for _, d := range []string{"store", "kv"} {
		_, err := os.Stat(filepath.Join(dataDir, d))
		require.ErrorIs(t, err, fs.ErrNotExist)
	}
}

// scenario: old-backup-under-the-new-key — a generation from before the change names K1, and restores on a server whose
// key is K2 and whose previous key is K1. The platform boots held; once it is released, the change runs.
func TestScenarioOldBackupUnderTheNewKey(t *testing.T) {
	s := newGSource(t, secretsKeyOf(1))
	s.create(t, genSecret("api", "hunter2"))
	s.cut(t)
	n := newKeyNode(t)
	n.configure(t, kvOnDisk+n.secrets(t, 2, ""))
	_, err := n.restore("run", "latest", "--from", s.target)
	require.ErrorContains(t, err, envelope.Fingerprint(secretsKeyOf(1)))

	n.configure(t, kvOnDisk+n.secrets(t, 2, n.previous(t, 1)))
	_, err = n.restore("run", "latest", "--from", s.target)
	require.NoError(t, err)
	c, stop := n.start(t)
	require.NotContains(t, n.logs.String(), changeEnded, "a held platform changes nothing")
	require.NoError(t, c.ReleaseHold(t.Context(), nil))
	n.waitEnded(t)
	stop()
	n.opens(t, 2, "hunter2", nil)
}

// scenario: no-plaintext-in-a-later-backup — a server moved its Secrets from plaintext under its first key: its unsealed
// backups carry no Secret value in plaintext, not even an earlier version that Badger still holds, of a value that the
// change moved or of one that a workload wrote again before it. While the change lasts, an unsealed backup refuses the
// start.
func TestScenarioNoPlaintextInALaterBackup(t *testing.T) {
	values := map[string]string{}
	markers := []string{"hunter2", base64.StdEncoding.EncodeToString([]byte("hunter2"))}
	for i := range 20 {
		values[fmt.Sprintf("user-%d", i)] = fmt.Sprintf("plaintext-marker-%d", i)
	}
	markers = append(markers, "plaintext-marker-")
	n := seeded(t, func(*keyNode) string { return kvOnDisk + "secrets:\n  allowUnencryptedStores: true\n" }, secretsvc.ModePlain, aesgcm.Keys{}, values)
	target := t.TempDir()
	n.configure(t, unsealedBackups(target)+n.secrets(t, 1, previousNone))
	require.ErrorContains(t, n.refused(t), "encryption.none")

	n.put(t, secretsvc.ModeSealed, aesgcm.Keys{Current: secretsKeyOf(1), PreviousNone: true}, map[string]string{"user-0": "renewed"})
	values["user-0"] = "renewed"
	n.configure(t, kvOnDisk+n.secrets(t, 1, previousNone))
	_, stop := n.start(t)
	n.waitEnded(t)
	stop()

	n.configure(t, unsealedBackups(target)+n.secrets(t, 1, ""))
	_, stop = n.start(t)
	require.Eventually(t, func() bool {
		gens, points := n.listed(t, target, envelope.Fingerprint(secretsKeyOf(1)))
		return len(gens) > 0 && len(points) > 0
	}, changeWithin, 100*time.Millisecond)
	stop()
	files := 0
	require.NoError(t, filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		data, err := os.ReadFile(path)
		for _, m := range markers {
			require.False(t, bytes.Contains(data, []byte(m)), "%s carries %q", path, m)
		}
		return err
	}))
	require.Greater(t, files, 4, "a generation and a KV base, each with its manifest")
	n.opens(t, 1, "hunter2", values)
}
