package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/gc"
	"github.com/pyvvo/funcd/internal/ownedstore"
	"github.com/pyvvo/funcd/internal/store"
)

// noPurge is a gc.BucketPurger that purges nothing: these tests collect no Bucket.
type noPurge struct{}

func (noPurge) Purge(context.Context, v1.NamespaceName, v1.ObjectName) error { return nil }

func storedWorkflow(t *testing.T, s store.Store, name v1.ObjectName, steps []string, kv ...v1.KVStoreEntry) *v1.Workflow {
	t.Helper()
	wf := &v1.Workflow{
		TypeMeta:   v1.TypeMeta{APIVersion: v1.KindWorkflow.GVK().APIVersion(), Kind: v1.KindWorkflow},
		ObjectMeta: v1.ObjectMeta{Name: name, Namespace: "default", ResourceGroup: "rg1"},
		Spec:       v1.WorkflowSpec{KVStores: kv},
	}
	for _, st := range steps {
		wf.Spec.Steps = append(wf.Spec.Steps, v1.WorkflowStep{Name: v1.ObjectName(st), Function: &v1.FunctionStep{Image: "oci:" + st}})
	}
	out, err := s.Create(context.Background(), wf)
	require.NoError(t, err)
	return out.(*v1.Workflow)
}

func getObj(t *testing.T, s store.Store, kind v1.Kind, name v1.ObjectName) v1.Object {
	t.Helper()
	o, err := s.Get(context.Background(), kind.GVK(), "default", name)
	require.NoError(t, err, "%s/%s", kind, name)
	return o
}

func gone(t *testing.T, s store.Store, kind v1.Kind, name v1.ObjectName) bool {
	t.Helper()
	_, err := s.Get(context.Background(), kind.GVK(), "default", name)
	return fault.KindOf(err) == fault.NotFound
}

func controllerUID(o v1.Object) v1.UID {
	r, _ := v1.ControllerOf(o.GetObjectMeta().OwnerReferences)
	return r.UID
}

func reasonOf(err error) string {
	var no *notOwnedError
	if errors.As(err, &no) {
		return no.reason
	}
	return ""
}

func storeKV(name v1.ObjectName, deletion v1.DeletionPolicy) v1.KVStoreEntry {
	return v1.KVStoreEntry{Name: name, Deletion: deletion, KVStoreSpec: v1.KVStoreSpec{Tables: []v1.KVTable{{Name: "t"}}}}
}

// scenario: recreated-workflow-takes-new-uid — step Functions naming a deleted gcwf's UID are re-stamped with the
// re-applied gcwf's UID, so two collector passes delete none of them (its KVStore part is
// TestScenarioRecreatedWorkflowNeedsHandover).
func TestScenarioRecreatedWorkflowTakesNewUid(t *testing.T) {
	s := newStore(t)
	m := NewMaterializer(s, fakeRuntimes{rt: "nodejs22"}, nil, 0)
	ctx := context.Background()
	old := storedWorkflow(t, s, "gcwf", []string{"s1", "s2"})
	require.NoError(t, m.Materialize(ctx, old))
	require.NoError(t, s.Delete(ctx, v1.KindWorkflow.GVK(), "default", "gcwf", ""))

	wf := storedWorkflow(t, s, "gcwf", []string{"s1", "s2"})
	require.NotEqual(t, old.UID, wf.UID)
	require.NoError(t, m.Materialize(ctx, wf))
	for _, c := range []struct {
		kind v1.Kind
		name v1.ObjectName
	}{{v1.KindFunction, "gcwf-s1"}, {v1.KindFunction, "gcwf-s2"}} {
		require.Equal(t, wf.UID, controllerUID(getObj(t, s, c.kind, c.name)), "%s carries the new UID", c.name)
	}

	col, err := gc.New(gc.Deps{Store: s, Purger: noPurge{}})
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, col.CollectNamespace(ctx, "default"))
	}
	require.False(t, gone(t, s, v1.KindFunction, "gcwf-s1"))
	require.False(t, gone(t, s, v1.KindFunction, "gcwf-s2"))
}

func TestMaterializeRefusesAFunctionItDoesNotOwn(t *testing.T) {
	s := newStore(t)
	m := NewMaterializer(s, fakeRuntimes{rt: "nodejs22"}, nil, 0)
	ctx := context.Background()

	a := storedWorkflow(t, s, "a", []string{"b-c"})
	require.NoError(t, m.Materialize(ctx, a))
	user := &v1.Function{
		TypeMeta:   v1.TypeMeta{APIVersion: v1.KindFunction.GVK().APIVersion(), Kind: v1.KindFunction},
		ObjectMeta: v1.ObjectMeta{Name: "u-s", Namespace: "default", ResourceGroup: "rg1"},
		Spec:       v1.FunctionSpec{Runtime: "nodejs22", Handler: "handle", Image: "oci:user"},
	}
	_, err := s.Create(ctx, user)
	require.NoError(t, err)
	before := map[v1.ObjectName]string{
		"a-b-c": getObj(t, s, v1.KindFunction, "a-b-c").GetObjectMeta().ResourceVersion,
		"u-s":   getObj(t, s, v1.KindFunction, "u-s").GetObjectMeta().ResourceVersion,
	}

	ab := storedWorkflow(t, s, "a-b", []string{"c"})
	require.Equal(t, "FunctionNotOwned", reasonOf(m.Materialize(ctx, ab)), "a-b's step c is a's a-b-c")
	u := storedWorkflow(t, s, "u", []string{"s"})
	require.Equal(t, "FunctionNotOwned", reasonOf(m.Materialize(ctx, u)), "u's step s is the user's u-s")
	for name, rv := range before {
		o := getObj(t, s, v1.KindFunction, name)
		require.Equal(t, rv, o.GetObjectMeta().ResourceVersion, "%s is not written", name)
	}
	require.Equal(t, a.UID, controllerUID(getObj(t, s, v1.KindFunction, "a-b-c")))
	require.Empty(t, getObj(t, s, v1.KindFunction, "u-s").GetObjectMeta().OwnerReferences)
}

func TestMaterializeRefusesAKVStoreAnotherOwnerControls(t *testing.T) {
	s := newStore(t)
	m := NewMaterializer(s, fakeRuntimes{rt: "nodejs22"}, nil, 0)
	ctx := context.Background()
	a := storedWorkflow(t, s, "a", []string{"x"}, storeKV("shared", v1.DeletionDelete))
	require.NoError(t, m.Materialize(ctx, a))
	rv := getObj(t, s, v1.KindKVStore, "shared").GetObjectMeta().ResourceVersion

	b := storedWorkflow(t, s, "b", []string{"y"}, storeKV("shared", v1.DeletionDelete))
	require.Equal(t, "KVStoreNotOwned", reasonOf(m.Materialize(ctx, b)))
	require.Equal(t, rv, getObj(t, s, v1.KindKVStore, "shared").GetObjectMeta().ResourceVersion, "no write")
	require.Equal(t, a.UID, controllerUID(getObj(t, s, v1.KindKVStore, "shared")))

	free := &v1.KVStore{
		TypeMeta:   v1.TypeMeta{APIVersion: v1.KindKVStore.GVK().APIVersion(), Kind: v1.KindKVStore},
		ObjectMeta: v1.ObjectMeta{Name: "free", Namespace: "default", ResourceGroup: "rg1"},
		Spec:       v1.KVStoreSpec{Tables: []v1.KVTable{{Name: "t"}}},
	}
	_, err := s.Create(ctx, free)
	require.NoError(t, err)
	c := storedWorkflow(t, s, "c", []string{"z"}, storeKV("free", v1.DeletionDelete))
	require.Equal(t, "KVStoreNotOwned", reasonOf(m.Materialize(ctx, c)), "an unowned store is not adopted")
	require.Empty(t, getObj(t, s, v1.KindKVStore, "free").GetObjectMeta().OwnerReferences)
}

func TestReconcileNotOwnedIsNotReadyAndRequeues(t *testing.T) {
	for _, period := range []time.Duration{0, 3 * time.Second} {
		s := newStore(t)
		m := NewMaterializer(s, fakeRuntimes{rt: "nodejs22"}, nil, period)
		r := NewWorkflowReconciler(s, m, nil, nil, 0)
		ctx := context.Background()
		storedWorkflow(t, s, "a", []string{"x"}, storeKV("shared", v1.DeletionDelete))
		_, err := r.Reconcile(ctx, controller.Request{GVK: v1.KindWorkflow.GVK(), Namespace: "default", Name: "a"})
		require.NoError(t, err)
		storedWorkflow(t, s, "b", []string{"y"}, storeKV("shared", v1.DeletionRetain))

		res, err := r.Reconcile(ctx, controller.Request{GVK: v1.KindWorkflow.GVK(), Namespace: "default", Name: "b"})
		require.NoError(t, err)
		want := period
		if want == 0 {
			want = controller.SupervisionPeriod
		}
		require.Equal(t, want, res.RequeueAfter)
		b := getObj(t, s, v1.KindWorkflow, "b").(*v1.Workflow)
		ready, ok := b.Status.Conditions.Get(condReady)
		require.True(t, ok)
		require.Equal(t, v1.ConditionFalse, ready.Status)
		require.Equal(t, "KVStoreNotOwned", ready.Reason)
		require.Equal(t, getObj(t, s, v1.KindWorkflow, "a").GetObjectMeta().UID, controllerUID(getObj(t, s, v1.KindKVStore, "shared")))
	}
}

func TestPruneFunctionsDeletesRemovedStepsOnly(t *testing.T) {
	s := newStore(t)
	m := NewMaterializer(s, fakeRuntimes{rt: "nodejs22"}, nil, 0)
	ctx := context.Background()
	wf := storedWorkflow(t, s, "gcwf", []string{"s1", "s2", "s3"}, storeKV("gcwf-state", v1.DeletionDelete), storeKV("gcwf-extra", v1.DeletionDelete))
	require.NoError(t, m.Materialize(ctx, wf))

	wf = getObj(t, s, v1.KindWorkflow, "gcwf").(*v1.Workflow)
	wf.Spec.Steps = wf.Spec.Steps[:2]
	wf.Spec.Steps[1].Function = &v1.FunctionStep{Ref: "elsewhere"}
	wf.Spec.KVStores = wf.Spec.KVStores[:1]
	require.NoError(t, m.Materialize(ctx, wf))

	require.False(t, gone(t, s, v1.KindFunction, "gcwf-s1"), "a kept image step stays")
	require.True(t, gone(t, s, v1.KindFunction, "gcwf-s2"), "a step changed to a function reference is pruned")
	require.True(t, gone(t, s, v1.KindFunction, "gcwf-s3"), "a removed step is pruned")
	require.False(t, gone(t, s, v1.KindKVStore, "gcwf-extra"), "KVStores are never pruned")
}

func TestPruneFunctionsLeavesAnotherUIDsFunction(t *testing.T) {
	s := newStore(t)
	m := NewMaterializer(s, fakeRuntimes{rt: "nodejs22"}, nil, 0)
	ctx := context.Background()
	old := storedWorkflow(t, s, "gcwf", []string{"s1", "s2"})
	require.NoError(t, m.Materialize(ctx, old))
	require.NoError(t, s.Delete(ctx, v1.KindWorkflow.GVK(), "default", "gcwf", ""))
	wf := storedWorkflow(t, s, "gcwf", []string{"s1"})
	require.NoError(t, m.Materialize(ctx, wf))
	require.Equal(t, old.UID, controllerUID(getObj(t, s, v1.KindFunction, "gcwf-s2")), "the collector, not the prune, reclaims a deleted namesake's step")
}

// scenario: workflow-owner (ADR-0275, its mapping) — a step's prefix owner becomes the step's materialized Function, and a
// declared lake's stays the Lake.
func TestScenarioWorkflowOwner(t *testing.T) {
	t.Parallel()
	wf := &v1.Workflow{ObjectMeta: v1.ObjectMeta{Name: "marts", Namespace: "default"}}
	wf.Spec.Lakes = []v1.LakeEntry{{Name: "lake"}}
	b := buildBucket(wf, &v1.BucketEntry{Name: "files", BucketSpec: v1.BucketSpec{Prefixes: []v1.BucketPrefix{
		{Name: "out", Owner: v1.FunctionOwner("query")}, {Name: "lake", Owner: v1.LakeOwner("lake")}, {Name: "free"},
	}}})
	require.Equal(t, []v1.BucketPrefix{
		{Name: "out", Owner: v1.FunctionOwner(v1.StepFunctionName("marts", "query"))},
		{Name: "lake", Owner: v1.LakeOwner("lake")},
		{Name: "free"},
	}, b.Spec.Prefixes)
}

// ADR-0379 Decision 8: a Workflow writes the Stores it defines, with its marker, the owner's step as the Function funcd
// creates for it and, under deletion: delete, the reference that takes the Store with the Workflow; a Secret of that name
// that is not the Workflow's is refused and stays as it is.
func TestMaterializeWritesTheStoresItDefines(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	m := NewMaterializer(s, fakeRuntimes{rt: "nodejs22"}, nil, 0)
	ctx := context.Background()
	defining := func(name v1.ObjectName, decls ...v1.SecretDeclaration) *v1.Workflow {
		wf := storedWorkflow(t, s, name, []string{"ingest"})
		wf.Spec.SecretDeclarations = decls
		out, err := s.Update(ctx, wf)
		require.NoError(t, err)
		return out.(*v1.Workflow)
	}
	wf := defining("orders",
		v1.SecretDeclaration{Name: "tokens", Type: v1.SecretTypeStore, Owner: v1.FunctionOwner("ingest"), Quota: v1.KVStoreQuota{MaxValueBytes: 64}},
		v1.SecretDeclaration{Name: "scratch", Type: v1.SecretTypeStore, Deletion: v1.DeletionDelete})
	require.NoError(t, m.Materialize(ctx, wf))
	tokens := getObj(t, s, v1.KindSecret, "tokens").(*v1.Secret)
	require.Equal(t, v1.SecretSpec{Type: v1.SecretTypeStore, Owner: v1.FunctionOwner(v1.StepFunctionName("orders", "ingest")),
		Quota: v1.KVStoreQuota{MaxValueBytes: 64}}, tokens.Spec)
	require.True(t, ownedstore.Marked(tokens.OwnerReferences, wf))
	require.Empty(t, controllerUID(tokens), "retain keeps the Store when the Workflow goes")
	scratch := getObj(t, s, v1.KindSecret, "scratch")
	require.True(t, ownedstore.Marked(scratch.GetObjectMeta().OwnerReferences, wf))
	require.Equal(t, wf.UID, controllerUID(scratch))

	config := &v1.Secret{TypeMeta: v1.TypeMeta{APIVersion: v1.KindSecret.GVK().APIVersion(), Kind: v1.KindSecret},
		ObjectMeta: v1.ObjectMeta{Name: "bank", Namespace: "default", ResourceGroup: "rg1"},
		Spec:       v1.SecretSpec{Data: map[string][]byte{"KEY": []byte("k")}}}
	_, err := s.Create(ctx, config)
	require.NoError(t, err)
	require.Equal(t, "StoreNotOwned", reasonOf(m.Materialize(ctx, defining("other", v1.SecretDeclaration{Name: "bank", Type: v1.SecretTypeStore}))))
	require.Equal(t, config.Spec, getObj(t, s, v1.KindSecret, "bank").(*v1.Secret).Spec)
}
