package function_test

import (
	"context"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/function"
	"github.com/pyvvo/funcd/internal/runtime"
)

// wholeLists is a runtime that finds one owner's workers itself, as the container drivers do, and counts each List of a
// whole namespace.
type wholeLists struct {
	runtime.Runtime
	n atomic.Int32
}

func (w *wholeLists) List(ctx context.Context, ns v1.NamespaceName) ([]runtime.Instance, error) {
	w.n.Add(1)
	return w.Runtime.List(ctx, ns)
}

func (w *wholeLists) ListOwner(ctx context.Context, ns v1.NamespaceName, kind v1.Kind, name v1.ObjectName) ([]runtime.Instance, error) {
	all, err := w.Runtime.List(ctx, ns)
	return slices.DeleteFunc(all, func(in runtime.Instance) bool { return in.OwnerKind != kind || in.Name != name }), err
}

// ADR-0016 warm-passthrough: a call asks the runtime about its own Function's workers only. A List of the namespace asks
// a container engine about each of its workers, so every worker that ran made every other Function's calls slower.
func TestACallAsksOnlyAboutItsOwnWorkers(t *testing.T) {
	t.Parallel()
	rt := &wholeLists{}
	h := newShimHarness(t, http.StatusOK, false, func(d *function.Deps) { rt.Runtime, d.Runtime = d.Runtime, rt })
	for _, name := range []string{"called", "idle"} {
		h.createFn(t, name)
		h.reconcile(t, name)
	}
	fn := h.getFn(t, "called")
	require.Equal(t, v1.PhaseReady, fn.Status.Phase)

	before := rt.n.Load()
	up, ready := h.upstream(t, "called")
	require.True(t, ready)
	require.NotEmpty(t, up)
	pinned, ready, err := pinnedUpstream(h, fn, v1.ObjectName(fn.Status.CurrentRevision))
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, up, pinned)
	require.Equal(t, before, rt.n.Load(), "neither call listed the namespace's workers")
}
