package v1alpha1

import (
	huma "github.com/danielgtaylor/huma/v2"

	"github.com/pyvvo/funcd/api/fault"
)

// Secret is a namespaced resource for sensitive values, of one of two types (ADR-0379): the configuration that people
// write, held in the object, or a Store, which holds what workloads write as entries in the KV engine.
type Secret struct {
	TypeMeta   `json:",inline"`
	ObjectMeta `json:"metadata"`
	Spec       SecretSpec   `json:"spec"`
	Status     SecretStatus `json:"status,omitzero"`
}

// SecretSpec is a config Secret's data, or a Store's owner and quota. SecretType says which.
type SecretSpec struct {
	Type SecretType        `json:"type,omitempty" doc:"Opaque, the default, for configuration that people write in data, or Store for what workloads write. A Store starts empty, its values are encrypted at rest, no API shows them, and an apply changes none of them. The type of an existing Secret never changes."`
	Data map[string][]byte `json:"data,omitempty" doc:"Only for type Opaque: the Secret's values by key, each in base64. Only a person writes them: no workload does. Each key is an environment-variable name: a letter or an underscore, then letters, digits and underscores; a key that starts with FUNCD_ never reaches a workload. Each value must be UTF-8 text with no NUL byte: a Function or a Lake that binds a Secret holding another value does not start."`
	// Owner may write the Store's keys through ctx.secret, as a KV table's owner writes the table (ADR-0327).
	Owner WorkloadRef `json:"owner,omitzero" doc:"Only for type Store: the one Function or Job that may write the Store's keys through ctx.secret, in its namespace, named with its kind, besides the writers that a RolesAssignment names, such as the Secret Data Writer role. The owner writes only while it binds the Store. With no owner, only those writers can write it."`
	// Quota caps a Store as it caps a KVStore (ADR-0292).
	Quota KVStoreQuota `json:"quota,omitzero" doc:"Only for type Store: caps on the Store's total size, on each value and on each key."`
}

// SecretStatus is a Store's observed state; a config Secret has none. Its Ready condition says whether the Store takes
// values, and Encrypted is False while the server keeps them in plaintext (ADR-0379 Decision 5).
type SecretStatus struct {
	Status `json:",inline"`
}

// SecretType is what a Secret is for: configuration that people write, or what workloads write (ADR-0379 Decision 1).
type SecretType string

const (
	// SecretTypeOpaque is the default: a config Secret, whose data people write (ADR-0022, F15).
	SecretTypeOpaque SecretType = "Opaque"
	// SecretTypeStore is a Secret whose entries workloads write (ADR-0379).
	SecretTypeStore SecretType = "Store"
)

// Schema carries SecretType's enum constraint into the generated OpenAPI (ADR-0048).
func (SecretType) Schema(huma.Registry) *huma.Schema {
	return enumSchema(string(SecretTypeOpaque), string(SecretTypeStore))
}

// GroupVersionKind returns the constant GVK for Secret.
func (s *Secret) GroupVersionKind() GroupVersionKind { return KindSecret.GVK() }

// GetStatus returns the shared Status pointer, implementing StatusObject.
func (s *Secret) GetStatus() *Status { return &s.Status.Status }

// IsStore reports whether s holds what workloads write.
func (s *Secret) IsStore() bool { return s.Spec.Type == SecretTypeStore }

// Validate performs envelope validation, then the rules of the Secret's type JSON Schema can't express: a config
// Secret's data keys are env-var names (ADR-0048), and it takes no owner and no quota; a Store takes no data, so no
// apply sets or erases an entry (ADR-0379 Decision 1).
func (s *Secret) Validate() error {
	const op = "Secret.Validate"
	if err := validateMeta(s.TypeMeta, &s.ObjectMeta, KindSecret); err != nil {
		return err
	}
	switch s.Spec.Type {
	case "", SecretTypeOpaque:
		if !s.Spec.Owner.IsZero() {
			return fault.Invalidf(op, "spec.owner applies to type Store: only a person writes this Secret; "+
				"set spec.type: Store on a Secret that a workload writes")
		}
		if s.Spec.Quota != (KVStoreQuota{}) {
			return fault.Invalidf(op, "spec.quota applies to type Store")
		}
		return validateEnvKeys(op, s.Spec.Data)
	case SecretTypeStore:
		if len(s.Spec.Data) > 0 {
			return fault.Invalidf(op, "spec.data applies to type Opaque: a Store holds only what workloads write")
		}
		if err := s.Spec.Owner.validate(op, "spec.owner", KindFunction, KindJob); err != nil {
			return err
		}
		return s.Spec.Quota.check(op, "spec.quota")
	}
	return fault.Invalidf(op, "spec.type %q must be %q or %q", s.Spec.Type, SecretTypeOpaque, SecretTypeStore)
}
