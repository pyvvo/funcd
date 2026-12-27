package workload_test

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/backup"
	"github.com/pyvvo/funcd/internal/backup/workload"
	"github.com/pyvvo/funcd/internal/blob/gocloud"
	"github.com/pyvvo/funcd/internal/kvstore"
	"github.com/pyvvo/funcd/internal/kvstore/badger"
	"github.com/pyvvo/funcd/internal/kvstore/memory"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
	secretsvc "github.com/pyvvo/funcd/internal/services/secret"
	"github.com/pyvvo/funcd/internal/snapshot"
	"github.com/pyvvo/funcd/internal/store"
	storemem "github.com/pyvvo/funcd/internal/store/memory"
	"github.com/pyvvo/funcd/internal/testkit/s3stub"
)

// secretServer is a server's metastore, KV engine and how it keeps the values of its Stores.
type secretServer struct {
	st      store.Store
	kv      kvstore.KV
	sealer  secretsvc.Sealer
	entries secretsvc.Entries
}

// newSecretServer is a server in namespace orders with Stores connections and copy and config Secret bank-api, sealing
// with key, or in mode without one.
func newSecretServer(t *testing.T, mode secretsvc.Mode, key byte) secretServer {
	t.Helper()
	s := secretServer{st: store.New(storemem.New()), kv: memory.New()}
	var err error
	s.sealer, err = secretsvc.NewSealer(mode, aesgcm.Keys{Current: bytes.Repeat([]byte{key}, 32)})
	require.NoError(t, err)
	s.entries = secretsvc.NewEntries(s.kv, s.sealer)
	for name, spec := range map[string]v1.SecretSpec{"connections": {Type: v1.SecretTypeStore}, "copy": {Type: v1.SecretTypeStore},
		"bank-api": {Data: map[string][]byte{"API_KEY": []byte("k")}}} {
		_, err := s.st.Create(t.Context(), &v1.Secret{TypeMeta: tm(v1.KindSecret), ObjectMeta: meta(name, "app"), Spec: spec})
		require.NoError(t, err)
	}
	return s
}

func (s secretServer) kind() workload.MemberKind {
	return workload.SecretStores(s.st, secretsvc.Stores.Prefix, s.sealer,
		s.kv.(interface{ SnapshotPrefix(string) snapshot.Source }).SnapshotPrefix, s.kv.(workload.KVLoader))
}

// scenario: store-restores-elsewhere — a Store's copy holds its values, not one server's sealing, so another server loads
// it into a Store and seals it under its own key; a server that takes no value refuses the load before it writes
// (ADR-0379 Decision 10).
func TestScenarioStoreRestoresElsewhere(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	from := newSecretServer(t, secretsvc.ModeSealed, 'a')
	disk, err := badger.Open(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, disk.(io.Closer).Close()) })
	from.kv, from.entries = disk, secretsvc.NewEntries(disk, from.sealer)
	want := map[string]string{"lea/drive/s42": "t1", "max/mail/s7": "t2"}
	for k, v := range want {
		require.NoError(t, from.entries.Put(ctx, "orders", "connections", k, []byte(v)))
	}
	target, err := gocloud.OpenWith(ctx, s3stub.New(t, nil).URL(), gocloud.OpenOptions{Static: &gocloud.StaticKey{ID: "AKIDOWNER", Secret: "s"}})
	require.NoError(t, err)
	const path = "orders/nightly-1-uid/"
	m, err := workload.Write(ctx, "orders", []workload.Member{{Kind: v1.KindSecret, Name: "connections"}}, []workload.MemberKind{from.kind()},
		workload.Options{Target: target, Path: path})
	require.NoError(t, err)
	require.Equal(t, "secret/connections", m.Members[0].Files[0].Name)
	member, _, ok := from.kind().Parse([]string{"secret", "connections", "part-00000"})
	require.True(t, ok)
	require.Equal(t, v1.BackupMember{Kind: v1.KindSecret, Name: "connections"}, member)
	open := func(ctx context.Context, f backup.StoreFile) func() (snapshot.Record, error) {
		return workload.Records(ctx, target, path, f, nil)
	}

	to := newSecretServer(t, secretsvc.ModeSealed, 'b')
	d, err := to.kind().Destination(ctx, "orders", v1.RestoreMember{Kind: v1.KindSecret, Name: "connections", As: "copy"})
	require.NoError(t, err)
	empty, err := d.IsEmpty(ctx)
	require.NoError(t, err)
	require.True(t, empty)
	require.NoError(t, d.Load(ctx, m.Members[0], open))
	for k, v := range want {
		got, found, err := to.entries.Get(ctx, "orders", "copy", k)
		require.NoError(t, err)
		require.True(t, found, k)
		require.Equal(t, v, string(got))
		stored, _, err := to.kv.Get(ctx, secretsvc.Stores.Prefix("orders", "copy")+k)
		require.NoError(t, err)
		require.Equal(t, byte(1), stored[0], "sealed as the destination seals")
		_, err = from.sealer.Open(secretsvc.Stores.Prefix("orders", "copy")+k, stored)
		require.ErrorContains(t, err, "another Secrets key")
	}

	require.NoError(t, to.entries.Put(ctx, "orders", "connections", "later", []byte("v")))
	d, err = to.kind().Destination(ctx, "orders", v1.RestoreMember{Kind: v1.KindSecret, Name: "connections", InPlace: true})
	require.NoError(t, err)
	require.NoError(t, d.Load(ctx, m.Members[0], open))
	keys, err := to.entries.List(ctx, "orders", "connections", "")
	require.NoError(t, err)
	require.Equal(t, []string{"lea/drive/s42", "max/mail/s7"}, keys, "in place, the copy alone")

	_, err = newSecretServer(t, secretsvc.ModeNoKey, 0).kind().Destination(ctx, "orders", v1.RestoreMember{Kind: v1.KindSecret, Name: "connections", As: "copy"})
	require.Equal(t, fault.Unavailable, fault.KindOf(err), "%v", err)
	require.ErrorContains(t, err, "EncryptionKeyMissing")
	_, err = to.kind().Destination(ctx, "orders", v1.RestoreMember{Kind: v1.KindSecret, Name: "connections", As: "bank-api"})
	require.Equal(t, fault.NotFound, fault.KindOf(err), "a config Secret is no destination: %v", err)
}

// A copy of a Store that takes no value now still holds what an earlier opt-in left in plaintext, and one whose value
// does not open fails, so no copy is missing a value it does not tell of (ADR-0379 Decision 10).
func TestStoreCopyOfAPendingStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	target, err := gocloud.OpenWith(ctx, s3stub.New(t, nil).URL(), gocloud.OpenOptions{Static: &gocloud.StaticKey{ID: "AKIDOWNER", Secret: "s"}})
	require.NoError(t, err)
	write := func(s secretServer, path string) (workload.Manifest, error) {
		return workload.Write(ctx, "orders", []workload.Member{{Kind: v1.KindSecret, Name: "connections"}}, []workload.MemberKind{s.kind()},
			workload.Options{Target: target, Path: path})
	}
	s := newSecretServer(t, secretsvc.ModeNoKey, 0)
	require.NoError(t, s.kv.Put(ctx, ".secret/orders/connections/a", []byte("\x00left")))
	m, err := write(s, "orders/a/")
	require.NoError(t, err)
	r, err := workload.Records(ctx, target, "orders/a/", m.Members[0].Files[0], nil)()
	require.NoError(t, err)
	_, v, err := workload.DecodeKV(r.Value)
	require.NoError(t, err)
	require.Equal(t, "left", string(v))

	sealed := newSecretServer(t, secretsvc.ModeSealed, 'a')
	require.NoError(t, sealed.kv.Put(ctx, ".secret/orders/connections/a", []byte("\x00left")))
	_, err = write(sealed, "orders/b/")
	require.ErrorContains(t, err, "in plaintext")
}

// Decision 10: a scope covers Stores only, by name, through its App, whose declared Secret counts when it is a Store as a
// ref does, or through its resource group; a config Secret named by a scope is no member.
func TestResolveSecretStores(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := newSecretServer(t, secretsvc.ModeMemory, 0).st
	_, err := st.Create(ctx, &v1.App{TypeMeta: tm(v1.KindApp), ObjectMeta: meta("hub", "app"), Spec: v1.AppSpec{Secrets: []v1.SecretDeclaration{
		{Name: "bank-api", Keys: []string{"API_KEY"}}, {Name: "copy"}, {Name: "gone"}, {Name: "connections", Type: v1.SecretTypeStore}}}})
	require.NoError(t, err)
	member := func(n v1.ObjectName) workload.Member { return workload.Member{Kind: v1.KindSecret, Name: n} }
	for name, tc := range map[string]struct {
		scope v1.BackupScope
		want  []workload.Member
	}{
		"names":          {v1.BackupScope{Secrets: []v1.ObjectName{"connections"}}, []workload.Member{member("connections")}},
		"app":            {v1.BackupScope{App: "hub"}, []workload.Member{member("copy"), member("connections")}},
		"resource group": {v1.BackupScope{ResourceGroup: "app"}, []workload.Member{member("connections"), member("copy")}},
	} {
		got, err := workload.Resolve(ctx, st, "orders", tc.scope, workload.DefaultLimits())
		require.NoError(t, err, name)
		require.Equal(t, tc.want, got, name)
	}
	for _, n := range []v1.ObjectName{"bank-api", "gone"} {
		_, err := workload.Resolve(ctx, st, "orders", v1.BackupScope{Secrets: []v1.ObjectName{n}}, workload.DefaultLimits())
		require.Equal(t, fault.NotFound, fault.KindOf(err), "%s: %v", n, err)
	}
}
