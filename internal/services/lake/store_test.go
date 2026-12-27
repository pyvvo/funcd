package lake_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/provider"
	lakesvc "github.com/pyvvo/funcd/internal/services/lake"
	"github.com/pyvvo/funcd/internal/store"
	storemem "github.com/pyvvo/funcd/internal/store/memory"
)

// keyLookup is an ownedstore.StoreKeys whose every key is there, unless its lookup fails.
type keyLookup struct{ err error }

func (k *keyLookup) Has(context.Context, v1.NamespaceName, v1.ObjectName, string) (bool, error) {
	return k.err == nil, k.err
}

// ADR-0379 Decision 11: while a Store that a Lake binds cannot be read, or a key that it declares cannot be looked up,
// an engine that runs keeps its environment and its supervision, and one that does not run waits, BindingResolveFailed:
// before its first start and after a restart, whatever the stored status says. Both come back by themselves, and a
// changed value then replaces the engine. A forbidden read still stops it (ADR-0321 Decision 5).
func TestUnreadableStoreKeepsTheEngine(t *testing.T) {
	t.Parallel()
	secrets, keys := &fakeSecrets{env: map[string]string{"QUACK_TOKEN": "t1"}}, &keyLookup{}
	down := fault.Unavailablef("test", "disk gone")
	for name, fails := range map[string]*error{"a bound Store": &secrets.err, "a declared key": &keys.err} {
		t.Run(name, func(t *testing.T) {
			st := store.New(storemem.New())
			seedLakeBucket(t, st)
			sec := &v1.Secret{TypeMeta: v1.TypeMeta{APIVersion: v1.KindSecret.GVK().APIVersion(), Kind: v1.KindSecret},
				ObjectMeta: v1.ObjectMeta{Name: "keys", Namespace: "default", ResourceGroup: "rg1"}, Spec: v1.SecretSpec{Type: v1.SecretTypeStore}}
			_, err := st.Create(t.Context(), sec)
			require.NoError(t, err)
			cs := mkLake("lake")
			cs.Spec.SecretDeclarations = []v1.SecretDeclaration{{Name: "keys", Keys: []string{"QUACK_TOKEN"}}}
			cs.Spec.Bindings.Secret = []v1.ObjectName{"keys"}
			_, err = st.Create(t.Context(), cs)
			require.NoError(t, err)

			var prov *fakeProvider
			var r *lakesvc.Reconciler
			start := func() {
				prov = &fakeProvider{status: provider.ProviderStatus{Running: 1, Ready: true, Address: "127.0.0.1:1"}}
				r = newReconciler(t, st, prov, func(d *lakesvc.ReconcilerDeps) {
					d.Secrets, d.StoreKeys = secrets, keys
					d.ReferentPollInterval = time.Second
				})
			}
			lake := func() *v1.Lake {
				obj, err := st.Get(t.Context(), v1.KindLake.GVK(), "default", "lake")
				require.NoError(t, err)
				return obj.(*v1.Lake)
			}
			pass := func() (*v1.Lake, time.Duration) {
				res, err := r.Reconcile(t.Context(), controller.Request{GVK: v1.KindLake.GVK(), Namespace: "default", Name: "lake"})
				require.NoError(t, err)
				return lake(), res.RequeueAfter
			}
			waits := func() {
				got, again := pass()
				ready, _ := got.Status.Conditions.Get("Ready")
				require.Equal(t, v1.PhasePending, got.Status.Phase)
				require.Equal(t, "BindingResolveFailed", ready.Reason)
				require.Equal(t, time.Second, again, "no event tells a Lake that its Store is readable")
				require.Empty(t, prov.converged, "no engine starts without its Store")
			}

			start()
			*fails = down
			waits()

			*fails, secrets.env = nil, map[string]string{"QUACK_TOKEN": "t1"}
			got, _ := pass()
			require.Equal(t, v1.PhaseReady, got.Status.Phase)
			torn := len(prov.tornDown)
			*fails = down
			for range 2 {
				got, again := pass()
				require.Equal(t, v1.PhaseReady, got.Status.Phase, "the engine that runs stays")
				require.Equal(t, time.Second, again)
			}
			require.Len(t, prov.converged, 3, "each pass converges, so an engine that died is started again")
			require.Equal(t, "t1", prov.lastSpec(t).Env["QUACK_TOKEN"], "with what it read")

			edited := lake()
			edited.Spec.Resources.Memory = "1Gi"
			_, err = st.Update(t.Context(), edited)
			require.NoError(t, err)
			got, _ = pass()
			require.Equal(t, got.Generation-1, got.Status.ObservedGeneration, "a spec whose bindings cannot be read is not observed yet")
			require.Len(t, prov.tornDown, torn)

			start()
			waits()

			*fails, secrets.env = nil, map[string]string{"QUACK_TOKEN": "t2"}
			got, _ = pass()
			require.Equal(t, v1.PhaseReady, got.Status.Phase)
			require.Equal(t, got.Generation, got.Status.ObservedGeneration)
			require.Equal(t, "t2", prov.lastSpec(t).Env["QUACK_TOKEN"])

			torn = len(prov.tornDown)
			secrets.err = fault.Forbiddenf("test", "denied")
			got, _ = pass()
			secrets.err = nil
			require.Equal(t, v1.PhasePending, got.Status.Phase)
			require.Greater(t, len(prov.tornDown), torn, "a forbidden read stops the engine")
			*fails = down
			started := len(prov.converged)
			got, _ = pass()
			*fails = nil
			require.Equal(t, v1.PhasePending, got.Status.Phase)
			require.Len(t, prov.converged, started, "a stopped engine keeps nothing")
		})
	}
}
