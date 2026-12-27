package workload

import (
	"cmp"
	"context"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/backup"
	"github.com/pyvvo/funcd/internal/snapshot"
	"github.com/pyvvo/funcd/internal/store"
)

// KVLoader is the KV driver's per-store load, teardown and listing (ADR-0222 LoadPrefix, ADR-0072 DropPrefix);
// LoadPrefix refuses Conflict when the store holds keys.
type KVLoader interface {
	LoadPrefix(ctx context.Context, prefix string, next func() (snapshot.Record, error)) error
	DropPrefix(prefix string) error
	List(ctx context.Context, prefix string) ([]string, error)
}

// KVStores is the KVStore kind: kv/<store>/ holds the driver's export of the store (ADR-0209 SnapshotPrefix; nil when
// the driver offers none), each record's value framed with its key's expiry (EncodeKV, ADR-0320), which a Restore loads
// with load into the KVStore as, or into the store itself, emptied first.
func KVStores(st store.Store, export func(prefix string) snapshot.Source, load KVLoader) MemberKind {
	return kvStores{kind: v1.KindKVStore, dir: "kv", prefix: KVPrefix, values: asStored{}, st: st, export: export, load: load}
}

// StoredValues turns what the KV engine keeps at record into what a copy holds, and back. Ready refuses a load before
// its first write.
type StoredValues interface {
	Ready(op string) error
	Open(record string, stored []byte) ([]byte, error)
	Seal(record string, value []byte) ([]byte, error)
}

// asStored copies a value as the engine keeps it.
type asStored struct{}

func (asStored) Ready(string) error                      { return nil }
func (asStored) Open(_ string, v []byte) ([]byte, error) { return v, nil }
func (asStored) Seal(_ string, v []byte) ([]byte, error) { return v, nil }

// kvStores is a kind whose stores live in the KV engine: each under prefix, its copy under dir.
type kvStores struct {
	kind   v1.Kind
	dir    string
	prefix func(v1.NamespaceName, v1.ObjectName) string
	values StoredValues
	st     store.Store
	export func(prefix string) snapshot.Source
	load   KVLoader
}

func (k kvStores) Kind() v1.Kind { return k.kind }

func (k kvStores) Write(ctx context.Context, w FileWriter, ns v1.NamespaceName, m Member) (MemberFile, error) {
	if k.export == nil {
		return MemberFile{}, fault.Unavailablef("workload.Write", "member %s/%s: the KV driver exports no store", m.Kind, m.Name)
	}
	prefix := k.prefix(ns, m.Name)
	f, err := w.File(ctx, k.dir+"/"+string(m.Name), func(emit func(snapshot.Record) error) error {
		_, err := k.export(prefix).Snapshot(ctx, func(r snapshot.Record) error {
			v, err := k.values.Open(prefix+string(r.Key), r.Value)
			if err != nil {
				return err
			}
			return emit(snapshot.Record{Key: r.Key, Value: EncodeKV(r.ExpiresAt, v)})
		})
		return err
	})
	if err != nil {
		return MemberFile{}, err
	}
	return MemberFile{Kind: m.Kind, Name: m.Name, Files: []backup.StoreFile{f}}, nil
}

func (k kvStores) Parse(seg []string) (v1.BackupMember, int, bool) {
	if len(seg) < 3 || seg[0] != k.dir {
		return v1.BackupMember{}, 0, false
	}
	return v1.BackupMember{Kind: k.kind, Name: v1.ObjectName(seg[1])}, 0, true
}

func (k kvStores) Destination(ctx context.Context, ns v1.NamespaceName, rm v1.RestoreMember) (Destination, error) {
	dest := cmp.Or(rm.As, rm.Name)
	obj, err := k.st.Get(ctx, k.kind.GVK(), ns, dest)
	if err == nil {
		err = holdsStore(obj)
	}
	if err == nil {
		err = k.values.Ready("workload.Destination")
	}
	if err != nil {
		return nil, err
	}
	return kvDestination{load: k.load, prefix: k.prefix(ns, dest), values: k.values, inPlace: rm.InPlace}, nil
}

type kvDestination struct {
	load    KVLoader
	prefix  string
	values  StoredValues
	inPlace bool
}

func (kvDestination) Prepare(context.Context) (func(), error) { return none, nil }

func (d kvDestination) IsEmpty(ctx context.Context) (bool, error) {
	if d.load == nil {
		return false, fault.Unavailablef("backup.Restore", "the KV driver loads no store")
	}
	keys, err := d.load.List(ctx, d.prefix)
	return len(keys) == 0, err
}

func (d kvDestination) Load(ctx context.Context, f MemberFile, open RecordOpener) error {
	if err := wantFiles(f, 1, 1); err != nil {
		return err
	}
	if d.inPlace {
		if err := d.Clear(ctx); err != nil {
			return err
		}
	}
	if d.load == nil {
		return fault.Unavailablef("backup.Restore", "the KV driver loads no store")
	}
	next := open(ctx, f.Files[0])
	return notEmpty(d.load.LoadPrefix(ctx, d.prefix, func() (snapshot.Record, error) {
		r, err := next()
		if err != nil {
			return r, err
		}
		at, v, err := DecodeKV(r.Value)
		if err == nil {
			v, err = d.values.Seal(d.prefix+string(r.Key), v)
		}
		return snapshot.Record{Key: r.Key, Value: v, ExpiresAt: at}, err
	}))
}

func (d kvDestination) Clear(context.Context) error {
	if d.load == nil {
		return nil
	}
	return d.load.DropPrefix(d.prefix)
}
