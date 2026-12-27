package v1alpha1

import (
	"fmt"

	"github.com/pyvvo/funcd/api/fault"
)

// Default per-op caps for a KVStore (ADR-0072): applied where the spec value is read when 0.
const (
	// DefaultMaxValueBytes is the default per-value cap (1 MiB) when KVStoreQuota.MaxValueBytes is 0.
	DefaultMaxValueBytes int64 = 1 << 20
	// MaxValueBytesLimit is the largest spec.quota.maxValueBytes a store may declare: the worker-node local API
	// buffers a KV put body up to this size, so a larger cap could never be served.
	MaxValueBytesLimit int64 = 1 << 20
	// DefaultMaxKeyBytes is the default per-key cap (1 KiB) when KVStoreQuota.MaxKeyBytes is 0.
	DefaultMaxKeyBytes int = 1024
	// MaxKeyBytesLimit is the largest spec.quota.maxKeyBytes a store may declare: the durable KV engine (Badger)
	// stores keys of at most 65000 bytes, and the stored key <ns>/<store>/<table>/<key> adds at most 192
	// bytes (three DNS labels and their slashes), so every key within this cap can be stored.
	MaxKeyBytesLimit int = 64000
)

// KVStore is a namespaced, owned KV resource (ADR-0072, reshaped by ADR-0073): a named domain with
// per-op caps, a set of sub-domains (tables) each with a single-writer owner, and a Ready lifecycle.
// A function reaches a table only through a Function.spec.bindings.kv binding (default-deny); the table's owner
// is the single writer. The store is one Badger prefix <ns>/<store>/; a table is <ns>/<store>/<table>/.
// Deletion-protected by referencing bindings and by non-empty data.
type KVStore struct {
	TypeMeta   `json:",inline"`
	ObjectMeta `json:"metadata"`
	Spec       KVStoreSpec   `json:"spec"`
	Status     KVStoreStatus `json:"status,omitempty"`
}

// KVStoreSpec is the desired state of a KVStore (ADR-0072/0073): the per-op caps the facade enforces
// before a write reaches the driver, and the store's sub-domains (tables). A 0 cap means "use the
// default" (read at enforcement time).
type KVStoreSpec struct {
	// Quota caps the store's total size, each value and each key (ADR-0292).
	Quota KVStoreQuota `json:"quota,omitzero" doc:"Caps on the store's total size, on each value and on each key."`
	// Tables are the store's sub-domains (ADR-0073): each is a key space <ns>/<store>/<table>/ with a
	// single-writer Owner. Table names are unique within the store (so a table has exactly one owner by
	// construction). Empty ⇒ a store with no writable sub-domains.
	Tables []KVTable `json:"tables,omitempty" doc:"The store's tables. A table is a key space that only its owner and the writers that a RolesAssignment names may write. Table names are unique within the store, and a store with no table has nothing a Function can write."`
}

// KVTable is one sub-domain of a KVStore (ADR-0073): a named key space with a single-writer owner.
// The typed-record engine (backlog) attaches its Schema/Indexes here (table-scoped) without a re-model.
type KVTable struct {
	// Name is the sub-domain name; a DNS-1123 label, unique within the store.
	Name string `json:"name" pattern:"^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$" doc:"The table's name, unique within the store."`
	// Owner is a writer by default, a Function or a Job in this store's namespace named with its kind (ADR-0351); a
	// writer-role grant adds others (ADR-0136). Cross-resource validity (the owner exists) is an admission, not Validate.
	Owner WorkloadRef `json:"owner,omitzero" doc:"The Function or Job that owns the table, in the store's namespace, named with its kind. The owner writes the table, and so does a principal that a RolesAssignment grants kv::write on the table, its store or its namespace, such as the KV Data Writer role. In a store that a Function or a Job declares, the owner defaults to that workload; in one that a Workflow declares, a Function owner names a step, and the Function that funcd creates for that step is the owner; in a KVStore applied on its own, a table with no owner is written only through such a grant. Every workload, the owner included, reaches the table through an entry of its spec.bindings.kv."`
}

// KVStoreStatus is the observed state of a KVStore (ADR-0072/0073): the reconciler sets Ready and the
// count of tables + the count of Function.spec.bindings.kv bindings referencing it. It embeds the shared Status
// (Phase + Conditions) so the controller's generic write-back seam (StatusObject.GetStatus) points at
// the live status.
type KVStoreStatus struct {
	Status `json:",inline"`
	// Tables is the number of sub-domains declared on the store (computed by the reconciler).
	Tables int `json:"tables,omitempty" doc:"The number of tables the store declares."`
	// Bindings is the number of Function.spec.bindings.kv entries referencing this store (computed by the reconciler).
	Bindings int `json:"bindings,omitempty" doc:"The number of Function spec.bindings.kv entries that name the store."`
}

// EffectiveMaxValueBytes returns the per-value cap, applying the default when it is 0 and clamping to
// MaxValueBytesLimit: a store persisted before Validate enforced the limit is never re-validated.
func (q KVStoreQuota) EffectiveMaxValueBytes() int64 {
	if q.MaxValueBytes <= 0 {
		return DefaultMaxValueBytes
	}
	return min(q.MaxValueBytes, MaxValueBytesLimit)
}

// EffectiveMaxKeyBytes returns the per-key cap, applying the default when it is 0 and clamping to
// MaxKeyBytesLimit: a store persisted before Validate enforced the limit is never re-validated.
func (q KVStoreQuota) EffectiveMaxKeyBytes() int {
	if q.MaxKeyBytes <= 0 {
		return DefaultMaxKeyBytes
	}
	return min(q.MaxKeyBytes, MaxKeyBytesLimit)
}

// check refuses, naming its field under path, a cap that is negative or above what a store can serve or hold, for a
// KVStore and for a Secret of type Store.
func (q KVStoreQuota) check(op, path string) error {
	if err := q.Validate(op, path); err != nil {
		return err
	}
	if q.MaxValueBytes < 0 {
		return fault.Invalidf(op, "%s.maxValueBytes (%d) must not be negative", path, q.MaxValueBytes)
	}
	if q.MaxValueBytes > MaxValueBytesLimit {
		return fault.Invalidf(op, "%s.maxValueBytes (%d) exceeds the largest servable value (%d bytes)", path, q.MaxValueBytes, MaxValueBytesLimit)
	}
	if q.MaxKeyBytes < 0 {
		return fault.Invalidf(op, "%s.maxKeyBytes (%d) must not be negative", path, q.MaxKeyBytes)
	}
	if q.MaxKeyBytes > MaxKeyBytesLimit {
		return fault.Invalidf(op, "%s.maxKeyBytes (%d) exceeds the largest storable key (%d bytes)", path, q.MaxKeyBytes, MaxKeyBytesLimit)
	}
	return nil
}

// GroupVersionKind returns the constant GVK for KVStore.
func (s *KVStore) GroupVersionKind() GroupVersionKind { return KindKVStore.GVK() }

// Validate performs envelope validation via the shared validateMeta helper, then the KVStoreSpec rules
// JSON Schema can't express: the caps are non-negative (0 ⇒ default), maxValueBytes is at most
// MaxValueBytesLimit and maxKeyBytes at most MaxKeyBytesLimit; and within the store, table names are unique (⇒ a table has exactly one owner) and
// each is a DNS-1123 label. Cross-resource rules (the owner exists) are an admission (ADR-0073), not
// structural Validate.
func (s *KVStore) Validate() error {
	const op = "KVStore.Validate"
	if err := validateMeta(s.TypeMeta, &s.ObjectMeta, KindKVStore); err != nil {
		return err
	}
	if err := s.Spec.Quota.check(op, "spec.quota"); err != nil {
		return err
	}
	return validateTables(op, "spec.tables", s.Spec.Tables)
}

// validateTables checks that each table name is a DNS-1123 label used once, naming each table under path. A Workflow
// runs it on each store it declares, whose tables the materializer copies into that KVStore (#927).
func validateTables(op, path string, tables []KVTable) error {
	seen := make(map[string]bool, len(tables))
	for i, tb := range tables {
		if !dnsLabel.MatchString(tb.Name) {
			return fault.Invalidf(op, "%s[%d].name %q is not a valid DNS-1123 label", path, i, tb.Name)
		}
		if seen[tb.Name] {
			return fault.Invalidf(op, "%s[%d].name %q is duplicated", path, i, tb.Name)
		}
		seen[tb.Name] = true
		if err := tb.Owner.validate(op, fmt.Sprintf("%s[%d].owner", path, i), KindFunction, KindJob); err != nil {
			return err // a Lake owns a prefix or a database, never a table (ADR-0351 Decision 3)
		}
	}
	return nil
}

// GetStatus returns the shared Status pointer, implementing StatusObject (the controller's write-back seam).
func (s *KVStore) GetStatus() *Status { return &s.Status.Status }
