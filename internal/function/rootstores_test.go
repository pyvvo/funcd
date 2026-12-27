package function_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/ownedstore"
)

// ADR-0379 Decision 8: a Function and a Job write the Stores they define, with their marker and, under deletion: delete,
// the reference that takes the Store with them; a Secret of that name that is not theirs holds them, StoreNotOwned, and
// stays as it is.
func TestRootsWriteTheStoresTheyDefine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, kind := range []v1.Kind{v1.KindFunction, v1.KindJob} {
		h := newJobHarness(t)
		// define stores the workload name, which defines decls, runs one pass of it and returns it with its Ready condition.
		define := func(name string, decls ...v1.SecretDeclaration) (v1.Object, v1.Condition) {
			if kind == v1.KindJob {
				h.createJob(t, name, func(s *v1.JobSpec) { s.SecretDeclarations = decls })
				h.reconcileJob(t, name)
				job := h.getJob(t, name)
				return job, readyOf(t, job)
			}
			h.createFn(t, name, 0, true)
			fn := h.getFn(t, name)
			fn.Spec.SecretDeclarations = decls
			_, err := h.st.Update(ctx, fn)
			require.NoError(t, err)
			h.reconcile(t, name)
			fn = h.getFn(t, name)
			ready, _ := fn.Status.Conditions.Get("Ready")
			return fn, ready
		}
		secret := func(name v1.ObjectName) *v1.Secret {
			obj, err := h.st.Get(ctx, v1.KindSecret.GVK(), "default", name)
			require.NoError(t, err, "%s/%s", kind, name)
			return obj.(*v1.Secret)
		}
		own := v1.WorkloadRef{Kind: kind, Name: "connect"}
		owner, _ := define("connect",
			v1.SecretDeclaration{Name: "tokens", Type: v1.SecretTypeStore, Owner: own, Quota: v1.KVStoreQuota{MaxValueBytes: 64}},
			v1.SecretDeclaration{Name: "scratch", Type: v1.SecretTypeStore, Owner: own, Deletion: v1.DeletionDelete})
		uid := owner.GetObjectMeta().UID
		tokens, scratch := secret("tokens"), secret("scratch")
		require.Equal(t, v1.SecretSpec{Type: v1.SecretTypeStore, Owner: own, Quota: v1.KVStoreQuota{MaxValueBytes: 64}}, tokens.Spec)
		require.True(t, ownedstore.Marked(tokens.OwnerReferences, owner), kind)
		require.False(t, v1.ControlledBy(tokens.OwnerReferences, kind, uid), "retain keeps the %s's Store", kind)
		require.True(t, ownedstore.Marked(scratch.OwnerReferences, owner), kind)
		require.True(t, v1.ControlledBy(scratch.OwnerReferences, kind, uid), kind)

		config := &v1.Secret{TypeMeta: v1.TypeMeta{APIVersion: v1.KindSecret.GVK().APIVersion(), Kind: v1.KindSecret},
			ObjectMeta: v1.ObjectMeta{Name: "bank", Namespace: "default", ResourceGroup: "rg1"},
			Spec:       v1.SecretSpec{Data: map[string][]byte{"KEY": []byte("k")}}}
		_, err := h.st.Create(ctx, config)
		require.NoError(t, err)
		_, ready := define("other", v1.SecretDeclaration{Name: "bank", Type: v1.SecretTypeStore, Owner: own})
		require.Equal(t, "StoreNotOwned", ready.Reason, "%s: %s", kind, ready.Message)
		require.Equal(t, config.Spec, secret("bank").Spec)
	}
}
