package workload

import (
	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/snapshot"
	"github.com/pyvvo/funcd/internal/store"
)

// SecretStores is the kind of a Secret of type Store (ADR-0379 Decision 10), copied as a KVStore: secret/<store>/ holds
// the driver's export of what lies under prefix, each value opened by values, inside the copy sealed to the schedule's
// recipients; a Restore loads it sealed as this server seals.
func SecretStores(st store.Store, prefix func(v1.NamespaceName, v1.ObjectName) string, values StoredValues,
	export func(prefix string) snapshot.Source, load KVLoader) MemberKind {
	return kvStores{kind: v1.KindSecret, dir: "secret", prefix: prefix, values: values, st: st, export: export, load: load}
}

// holdsStore is fault.NotFound for a Secret that holds configuration: as a member or a destination it is no store.
func holdsStore(obj v1.Object) error {
	if s, ok := obj.(*v1.Secret); ok && !s.IsStore() {
		return fault.NotFoundf("workload.Secret", "Secret %q holds configuration: only a Secret of type Store is copied and restored", s.Name)
	}
	return nil
}
