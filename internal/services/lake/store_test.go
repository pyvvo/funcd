package lake_test

import (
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

// ADR-0379 Decision 11: a bound Store that cannot be read for now stops no engine that runs, and a Lake whose engine
// does not run yet waits, BindingResolveFailed; both come back by themselves, and a changed value then replaces the
// engine. A forbidden read still stops it (ADR-0321 Decision 5).
func TestUnreadableStoreKeepsTheEngine(t *testing.T) {
	t.Parallel()
	st := store.New(storemem.New())
	seedLakeBucket(t, st)
	secrets := &fakeSecrets{err: fault.Unavailablef("test", "EncryptionKeyMissing")}
	prov := &fakeProvider{status: provider.ProviderStatus{Running: 1, Ready: true, Address: "127.0.0.1:1"}}
	r := newReconciler(t, st, prov, func(d *lakesvc.ReconcilerDeps) {
		d.Secrets = secrets
		d.ReferentPollInterval = time.Second
	})
	cs := mkLake("lake")
	cs.Spec.Bindings.Secret = []v1.ObjectName{"keys"}
	_, err := st.Create(t.Context(), cs)
	require.NoError(t, err)
	pass := func() (*v1.Lake, time.Duration) {
		res, err := r.Reconcile(t.Context(), controller.Request{GVK: v1.KindLake.GVK(), Namespace: "default", Name: "lake"})
		require.NoError(t, err)
		obj, err := st.Get(t.Context(), v1.KindLake.GVK(), "default", "lake")
		require.NoError(t, err)
		return obj.(*v1.Lake), res.RequeueAfter
	}

	got, again := pass()
	ready, _ := got.Status.Conditions.Get("Ready")
	require.Equal(t, "BindingResolveFailed", ready.Reason)
	require.Equal(t, time.Second, again, "no event tells a Lake that its Store is Ready")
	require.Empty(t, prov.converged, "no engine starts without its Store")

	secrets.err, secrets.env = nil, map[string]string{"QUACK_TOKEN": "t1"}
	got, _ = pass()
	require.Equal(t, v1.PhaseReady, got.Status.Phase)
	torn, started := len(prov.tornDown), len(prov.converged)
	secrets.err = fault.Unavailablef("test", "disk gone")
	got, again = pass()
	require.Equal(t, v1.PhaseReady, got.Status.Phase, "the engine that runs stays")
	require.Equal(t, time.Second, again)
	require.Len(t, prov.tornDown, torn)
	require.Len(t, prov.converged, started, "nor does it get an environment without the Store's values")

	secrets.err, secrets.env = nil, map[string]string{"QUACK_TOKEN": "t2"}
	pass()
	require.Equal(t, "t2", prov.converged[len(prov.converged)-1].Env["QUACK_TOKEN"])

	secrets.err = fault.Forbiddenf("test", "denied")
	got, _ = pass()
	require.Equal(t, v1.PhasePending, got.Status.Phase)
	require.Greater(t, len(prov.tornDown), torn, "a forbidden read stops the engine")
}
