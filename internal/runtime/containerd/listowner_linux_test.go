package containerd

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/runtime"
)

// askedContainers records the id of every container it is asked for.
type askedContainers struct {
	*memContainers
	mu    sync.Mutex
	asked []string
}

func (a *askedContainers) Get(ctx context.Context, id string) (containers.Container, error) {
	a.mu.Lock()
	a.asked = append(a.asked, id)
	a.mu.Unlock()
	return a.memContainers.Get(ctx, id)
}

func (a *askedContainers) take() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	asked := a.asked
	a.asked = nil
	slices.Sort(asked)
	return slices.Compact(asked)
}

// A call looks its Function's workers up, so that lookup asks containerd about those alone, however many others run:
// each one asked about took about 1.5 ms on a small arm64 board.
func TestWorkersOfOneOwnerAskAboutNoOther(t *testing.T) {
	t.Parallel()
	ctx := leases.WithLease(context.Background(), "one-owner")
	cs, layer, manifest := fakeImage(t)
	const image = "funcd/one-owner:latest"
	ctrs := &askedContainers{memContainers: &memContainers{records: map[string]containers.Container{}}}
	snap := &memSnapshotter{rootfs: t.TempDir(), keys: map[string]bool{layer.String(): true}}
	client := fakeClient(t, cs, images.Image{Name: image, Target: manifest}, ctrs, map[string]snapshots.Snapshotter{"overlayfs": snap})
	d := &driver{cfg: Config{Logger: slog.Default()}, client: client, cni: attachedCNI{}, bootRoot: t.TempDir(), fifoDir: t.TempDir(), instances: map[runtime.InstanceID]*worker{}}
	for _, spec := range []runtime.WorkerSpec{
		{Namespace: "default", Name: "called", OwnerKind: v1alpha1.KindFunction, Revision: "called-1"},
		{Namespace: "default", Name: "idle", OwnerKind: v1alpha1.KindFunction, Revision: "idle-1"},
		{Namespace: "default", Name: "called", OwnerKind: v1alpha1.KindLake},
		{Namespace: "elsewhere", Name: "called", OwnerKind: v1alpha1.KindFunction, Revision: "called-2"},
	} {
		spec.Image = image
		_, err := d.Create(ctx, spec)
		require.NoError(t, err)
	}

	ctrs.take()
	insts, err := runtime.ListOwner(ctx, d, "default", v1alpha1.KindFunction, "called")
	require.NoError(t, err)
	require.Len(t, insts, 1, "neither the Lake of that name nor the Function of another namespace")
	require.Equal(t, runtime.NewInstanceID("default", "called", "called-1", 0), insts[0].ID)
	require.Len(t, ctrs.take(), 1)

	insts, err = d.List(ctx, "default")
	require.NoError(t, err)
	require.Len(t, insts, 3)
	require.Len(t, ctrs.take(), 3, "a List of the namespace asks about each of its workers")
}
