package admission

import (
	"context"
	"slices"
	"strings"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
)

// --- secret-store (ADR-0379 Decisions 1 and 9): Update and Delete on Secret ----------------------------------

type secretStore struct {
	r StoreReader
	p KVProber
	// prefix is where a Store's entries live in the KV engine.
	prefix func(ns v1.NamespaceName, name v1.ObjectName) string
}

// NewSecretStoreAdmission returns the Validating admission "secret-store": the type of an existing Secret never changes,
// since its data and a Store's entries live in different places; and a Store is protected as a KVStore (ADR-0073), so its
// delete is Conflict while a Function, a Job, a Lake or an add-on object binds it, or while it holds entries. A config
// Secret's delete has no guard.
func NewSecretStoreAdmission(r StoreReader, p KVProber, prefix func(ns v1.NamespaceName, name v1.ObjectName) string) Admission {
	return secretStore{r: r, p: p, prefix: prefix}
}

func (secretStore) Name() string { return "secret-store" }
func (secretStore) Phase() Phase { return Validating }

func (secretStore) Handles(gvk v1.GroupVersionKind, op Operation) bool {
	return gvk == v1.KindSecret.GVK() && (op == Update || op == Delete)
}

func (a secretStore) Admit(ctx context.Context, req Request) (v1.Object, error) {
	const op = "admission.secret-store"
	old, ok := req.Old.(*v1.Secret)
	if !ok {
		return req.Object, nil
	}
	if req.Operation == Update {
		if next, ok := req.Object.(*v1.Secret); ok && next.IsStore() != old.IsStore() {
			return nil, fault.Invalidf(op, "spec.type of an existing Secret never changes: delete Secret %q, then create it with the type you want", old.Name)
		}
		return req.Object, nil
	}
	if !old.IsStore() {
		return req.Old, nil
	}
	for _, kind := range []v1.Kind{v1.KindFunction, v1.KindJob, v1.KindLake, v1.KindAddonObject} {
		objs, err := a.r.List(ctx, kind.GVK(), old.Namespace)
		if err != nil {
			return nil, fault.Wrapf(err, fault.Internal, op, "list the %ss of %q", kind, old.Namespace)
		}
		for _, o := range objs {
			if slices.Contains(boundSecrets(o), old.Name) {
				return nil, fault.Conflictf(op, "Secret %q is bound by %s %q; remove the binding first", old.Name,
					strings.ToLower(string(kind)), o.GetObjectMeta().Name)
			}
		}
	}
	has, err := a.p.HasAny(ctx, a.prefix(old.Namespace, old.Name))
	if err != nil {
		return nil, fault.Wrapf(err, fault.Internal, op, "probe Secret %q for entries", old.Name)
	}
	if has {
		return nil, fault.Conflictf(op, "Secret %q still holds what workloads wrote; delete its keys first", old.Name)
	}
	return req.Old, nil
}

// boundSecrets are the Secrets o's spec.bindings.secret names.
func boundSecrets(o v1.Object) []v1.ObjectName {
	switch o := o.(type) {
	case *v1.Function:
		return o.Spec.Bindings.Secret
	case *v1.Job:
		return o.Spec.Bindings.Secret
	case *v1.Lake:
		return o.Spec.Bindings.Secret
	case *v1.AddonObject:
		return o.Spec.Bindings.Secret
	}
	return nil
}
