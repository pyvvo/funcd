package secret

import (
	"context"
	"slices"
	"strings"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/kvstore"
	kvsvc "github.com/pyvvo/funcd/internal/services/kv"
)

// Stores is the Stores' space in the KV engine (ADR-0379 Decision 3).
//
//nolint:gochecknoglobals // a constant of a struct type
var Stores = kvsvc.Space{Kind: v1.KindSecret, Root: ".secret/", Quarantine: ".quarantine.secret/", Holds: func(obj v1.Object) bool {
	s, ok := obj.(*v1.Secret)
	return ok && s.IsStore()
}}

// Entries is the Stores' data over the KV driver. An absent key is found false, never an error.
type Entries interface {
	Get(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string) (value []byte, found bool, err error)
	List(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, prefix string) ([]string, error)
	Put(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string, value []byte) error
	Delete(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string) error
	// Has reports whether the Store holds key, without opening its value, so also while Stores take no value.
	Has(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string) (bool, error)
	// Env is the entries named like an environment variable, what a reader that loads whole Secrets takes from a Store
	// (ADR-0379 Decision 11).
	Env(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName) (map[string][]byte, error)
}

type entries struct {
	kv     kvstore.KV
	sealer Sealer
}

// NewEntries is the Stores' data in kv, its values kept as sealer keeps them.
func NewEntries(kv kvstore.KV, sealer Sealer) Entries { return entries{kv: kv, sealer: sealer} }

func (e entries) Get(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string) ([]byte, bool, error) {
	if err := e.sealer.Ready("secret.entries.Get"); err != nil {
		return nil, false, err
	}
	record := Stores.Prefix(ns, store) + key
	stored, found, err := e.kv.Get(ctx, record)
	if err != nil || !found {
		return nil, false, err
	}
	value, err := e.sealer.Open(record, stored)
	return value, err == nil, err
}

func (e entries) List(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, prefix string) ([]string, error) {
	if err := e.sealer.Ready("secret.entries.List"); err != nil {
		return nil, err
	}
	return e.keys(ctx, ns, store, prefix)
}

func (e entries) keys(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, prefix string) ([]string, error) {
	root := Stores.Prefix(ns, store)
	records, err := e.kv.List(ctx, root+prefix)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(records))
	for i, r := range records {
		out[i] = strings.TrimPrefix(r, root)
	}
	slices.Sort(out)
	return out, nil
}

func (e entries) Put(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string, value []byte) error {
	record := Stores.Prefix(ns, store) + key
	stored, err := e.sealer.Seal(record, value)
	if err != nil {
		return err
	}
	if c, ok := e.kv.(kvstore.Conditional); ok {
		_, err = c.PutIf(ctx, record, stored, kvstore.Write{DropOlder: true})
		return err
	}
	return e.kv.Put(ctx, record, stored)
}

func (e entries) Delete(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string) error {
	if err := e.sealer.Ready("secret.entries.Delete"); err != nil {
		return err
	}
	return e.kv.Delete(ctx, Stores.Prefix(ns, store)+key)
}

// Has's and Env's failures are Unavailable, so a reader keeps what it runs with until a later pass reads the Store.
func (e entries) Has(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string) (bool, error) {
	_, found, err := e.kv.Get(ctx, Stores.Prefix(ns, store)+key)
	if err != nil {
		return false, fault.Wrapf(err, fault.Unavailable, "secret.entries.Has", "read Store %q", store)
	}
	return found, nil
}

func (e entries) Env(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName) (map[string][]byte, error) {
	const op = "secret.entries.Env"
	keys, err := e.List(ctx, ns, store, "")
	if err != nil {
		return nil, fault.Wrapf(err, fault.Unavailable, op, "read Store %q", store)
	}
	out := map[string][]byte{}
	for _, k := range keys {
		if !v1.IsEnvName(k) {
			continue
		}
		v, found, err := e.Get(ctx, ns, store, k)
		if err != nil {
			return nil, fault.Wrapf(err, fault.Unavailable, op, "read Store %q", store)
		}
		if found {
			out[k] = v
		}
	}
	return out, nil
}
