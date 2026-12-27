package provider

import (
	"context"
	"log/slog"
	"sync"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
)

// Engines is a reconciler's Runtime that remembers what each engine it runs read from its object's bindings, since an
// engine that runs keeps its environment while a bound Store cannot be read (ADR-0379 Decision 11). It starts empty: no
// engine of an earlier run is left, so what a stored status says of one is no evidence that it runs.
type Engines struct {
	Runtime
	logger *slog.Logger
	mu     sync.Mutex
	read   map[ProviderRef]ReadEnv
}

// ReadEnv is what the bindings of an object held, read for one of its generations.
type ReadEnv struct {
	Env        map[string]string
	Generation int64
	uid        v1.UID
}

// NewEngines wraps rt for one reconciler.
func NewEngines(rt Runtime, logger *slog.Logger) *Engines {
	return &Engines{Runtime: rt, logger: logger, read: map[ProviderRef]ReadEnv{}}
}

// OrKept is what m's engine takes in this pass: env and err as m's bindings answered or, when a Store cannot be read for
// now (err is Unavailable) and m's engine runs, what that engine read, with kept true. A pass that keeps it goes on, so
// an engine that died is started again and one whose key pair ages is replaced.
func (e *Engines) OrKept(ctx context.Context, m *v1.ObjectMeta, env map[string]string, err error) (run ReadEnv, kept bool, _ error) {
	if fault.KindOf(err) != fault.Unavailable {
		return ReadEnv{Env: env, Generation: m.Generation, uid: m.UID}, false, err
	}
	e.mu.Lock()
	run, ok := e.read[ProviderRef{Namespace: m.Namespace, Name: m.Name}]
	e.mu.Unlock()
	if !ok || run.uid != m.UID {
		return ReadEnv{}, false, err
	}
	e.logger.WarnContext(ctx, "a bound Store cannot be read; the engine keeps its environment", "object",
		string(m.Namespace)+"/"+string(m.Name), "error", err)
	return run, true, nil
}

// Keep records that ref's engine runs with run, once a Converge with it did not fail.
func (e *Engines) Keep(ref ProviderRef, run ReadEnv) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.read[ref] = run
}

// Teardown stops ref's engine, whose next one waits until its bindings are read again.
func (e *Engines) Teardown(ctx context.Context, ref ProviderRef) error {
	e.mu.Lock()
	delete(e.read, ref)
	e.mu.Unlock()
	return e.Runtime.Teardown(ctx, ref)
}
