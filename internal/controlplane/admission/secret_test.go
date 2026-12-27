package admission_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/controlplane/admission"
)

// objects is a StoreReader over objects of any kind, all in "default".
type objects []v1.Object

func (r objects) List(_ context.Context, gvk v1.GroupVersionKind, _ v1.NamespaceName) ([]v1.Object, error) {
	var out []v1.Object
	for _, o := range r {
		if o.GroupVersionKind() == gvk {
			out = append(out, o)
		}
	}
	return out, nil
}

func named[T v1.Object](kind v1.Kind, name v1.ObjectName, edit func(T)) T {
	obj, _ := v1.NewObject(kind)
	o := obj.(T)
	m := o.GetObjectMeta()
	m.Name, m.Namespace, m.ResourceGroup = name, "default", "rg1"
	if edit != nil {
		edit(o)
	}
	return o
}

func secretOf(spec v1.SecretSpec) *v1.Secret {
	return named(v1.KindSecret, "connections", func(s *v1.Secret) { s.Spec = spec })
}

func secretPrefix(ns v1.NamespaceName, name v1.ObjectName) string {
	return "secrets/" + string(ns) + "/" + string(name) + "/"
}

// ADR-0379 Decision 1: an update keeps a Secret's type; no type and Opaque are one.
func TestSecretTypeNeverChanges(t *testing.T) {
	t.Parallel()
	adm := admission.NewSecretStoreAdmission(objects{}, keyProber{}, secretPrefix)
	require.True(t, adm.Handles(v1.KindSecret.GVK(), admission.Update))
	require.False(t, adm.Handles(v1.KindSecret.GVK(), admission.Create))
	update := func(from, to v1.SecretType) error {
		_, err := adm.Admit(t.Context(), admission.Request{Operation: admission.Update, GVK: v1.KindSecret.GVK(),
			Old: secretOf(v1.SecretSpec{Type: from}), Object: secretOf(v1.SecretSpec{Type: to})})
		return err
	}
	require.NoError(t, update("", v1.SecretTypeOpaque))
	require.NoError(t, update(v1.SecretTypeStore, v1.SecretTypeStore))
	for _, c := range [][2]v1.SecretType{{"", v1.SecretTypeStore}, {v1.SecretTypeStore, v1.SecretTypeOpaque}, {v1.SecretTypeStore, ""}} {
		err := update(c[0], c[1])
		require.Equal(t, fault.Invalid, fault.KindOf(err), "%v: %v", c, err)
		require.ErrorContains(t, err, "never changes")
	}
}

// scenario: store-delete-refused — a Store that a Function, a Job, a Lake or an add-on object binds, or that holds
// entries, cannot be deleted, and the refusal names what holds it; a config Secret, bound or not, can (ADR-0379
// Decision 9).
func TestScenarioStoreDeleteRefused(t *testing.T) {
	t.Parallel()
	bound := []v1.ObjectName{"bank-api", "connections"}
	del := func(r objects, p keyProber, spec v1.SecretSpec) error {
		_, err := admission.NewSecretStoreAdmission(r, p, secretPrefix).Admit(t.Context(),
			admission.Request{Operation: admission.Delete, GVK: v1.KindSecret.GVK(), Old: secretOf(spec)})
		return err
	}
	store := v1.SecretSpec{Type: v1.SecretTypeStore}
	for want, o := range map[string]v1.Object{
		`bound by function "f"`:    named(v1.KindFunction, "f", func(o *v1.Function) { o.Spec.Bindings.Secret = bound }),
		`bound by job "j"`:         named(v1.KindJob, "j", func(o *v1.Job) { o.Spec.Bindings.Secret = bound }),
		`bound by lake "l"`:        named(v1.KindLake, "l", func(o *v1.Lake) { o.Spec.Bindings.Secret = bound }),
		`bound by addonobject "a"`: named(v1.KindAddonObject, "a", func(o *v1.AddonObject) { o.Spec.Bindings.Secret = bound }),
	} {
		err := del(objects{o}, nil, store)
		require.Equal(t, fault.Conflict, fault.KindOf(err), "%s: %v", want, err)
		require.ErrorContains(t, err, want)
		require.NoError(t, del(objects{o}, keyProber{"secrets/default/connections/a"}, v1.SecretSpec{}), "a config Secret has no guard")
	}
	err := del(nil, keyProber{"secrets/default/connections/a"}, store)
	require.Equal(t, fault.Conflict, fault.KindOf(err), "%v", err)
	require.ErrorContains(t, err, "still holds")
	require.NoError(t, del(nil, keyProber{"secrets/default/connections2/a"}, store), "another Store's entries")
}

// ADR-0379 Decision 8: an omitted owner of a Store that a Function or a Job defines is that workload; an owner that is
// set stays, and a declared Secret gets none.
func TestDefinedStoreIsItsDefinersOwn(t *testing.T) {
	t.Parallel()
	decls := func() []v1.SecretDeclaration {
		return []v1.SecretDeclaration{{Name: "mine", Type: v1.SecretTypeStore}, {Name: "theirs", Type: v1.SecretTypeStore, Owner: v1.JobOwner("stack")}, {Name: "bank-api"}}
	}
	adm := admission.NewFunctionStoreOwnerAdmission()
	for kind, o := range map[v1.Kind]v1.Object{
		v1.KindFunction: named(v1.KindFunction, "connect", func(o *v1.Function) { o.Spec.SecretDeclarations = decls() }),
		v1.KindJob:      named(v1.KindJob, "connect", func(o *v1.Job) { o.Spec.SecretDeclarations = decls() }),
	} {
		got, err := adm.Admit(t.Context(), admission.Request{Operation: admission.Create, GVK: kind.GVK(), Object: o})
		require.NoError(t, err)
		var out []v1.SecretDeclaration
		switch o := got.(type) {
		case *v1.Function:
			out = o.Spec.SecretDeclarations
		case *v1.Job:
			out = o.Spec.SecretDeclarations
		}
		require.Equal(t, v1.WorkloadRef{Kind: kind, Name: "connect"}, out[0].Owner)
		require.Equal(t, v1.JobOwner("stack"), out[1].Owner)
		require.True(t, out[2].Owner.IsZero())
	}
}
