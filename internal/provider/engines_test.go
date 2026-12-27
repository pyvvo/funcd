package provider_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/provider"
)

type stoppedRuntime struct{ provider.Runtime }

func (stoppedRuntime) Teardown(context.Context, provider.ProviderRef) error { return nil }

// ADR-0379 Decision 11: only a read that failed for now keeps an environment, and only for the object whose engine this
// process runs: not for one created again under its name, nor once the engine stops.
func TestEnginesKeepAnEnvironment(t *testing.T) {
	t.Parallel()
	e := provider.NewEngines(stoppedRuntime{}, slog.New(slog.DiscardHandler))
	m := &v1.ObjectMeta{Namespace: "default", Name: "lake", UID: "u1", Generation: 1}
	ref := provider.ProviderRef{Namespace: "default", Name: "lake"}
	down := fault.Unavailablef("test", "disk gone")

	_, kept, err := e.OrKept(t.Context(), m, nil, down)
	require.False(t, kept)
	require.Equal(t, down, err, "no engine runs yet")

	read, kept, err := e.OrKept(t.Context(), m, map[string]string{"K": "v1"}, nil)
	require.NoError(t, err)
	require.False(t, kept)
	e.Keep(ref, read)
	m.Generation = 2
	got, kept, err := e.OrKept(t.Context(), m, nil, down)
	require.NoError(t, err)
	require.True(t, kept)
	require.Equal(t, map[string]string{"K": "v1"}, got.Env)
	require.Equal(t, int64(1), got.Generation, "what was read for generation 1")

	for _, other := range []error{fault.NotFoundf("test", "gone"), fault.Forbiddenf("test", "denied"), fault.Internalf("test", "broken")} {
		_, kept, err = e.OrKept(t.Context(), m, nil, other)
		require.False(t, kept)
		require.Equal(t, other, err)
	}
	again := *m
	again.UID = "u2"
	_, kept, err = e.OrKept(t.Context(), &again, nil, down)
	require.False(t, kept, "an object created again reads for itself")
	require.Equal(t, down, err)

	require.NoError(t, e.Teardown(t.Context(), ref))
	_, kept, _ = e.OrKept(t.Context(), m, nil, down)
	require.False(t, kept, "a stopped engine keeps nothing")
}
