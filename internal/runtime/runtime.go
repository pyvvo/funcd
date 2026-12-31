// Package runtime is the function worker port (ADR-0011): create, start, stop,
// observe, and harvest logs from a worker instance (one replica of a function).
//
// The port is driver-independent and imports no container library. Two drivers
// implement it: a cross-platform process driver (internal/runtime/process — the
// dev/e2e/CI driver) and a Linux-only containerd/runc driver
// (internal/runtime/containerd). The controller maps Function/Revision/RuntimeClass
// (ADR-0003) into a WorkerSpec; this port does not read resources, and functions
// never call it (internal-plane only).
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/runtime/workerpipe"
)

// ErrImageUnavailable is wrapped, with kind fault.NotFound, by a driver's Create when the worker image is absent: a
// ref the driver may not pull, or a pull that finds no such image (ADR-0149 Decision 3).
var ErrImageUnavailable = errors.New("image is not available")

// InstanceID identifies one worker instance (a function replica).
type InstanceID string

// State is the lifecycle state of a worker instance.
type State string

const (
	// StateCreated means the worker exists but its process is not started.
	StateCreated State = "created"
	// StateRunning means the worker process is running.
	StateRunning State = "running"
	// StateStopped means the worker process exited or was stopped.
	StateStopped State = "stopped"
	// StateFailed means the worker process exited abnormally.
	StateFailed State = "failed"
)

// Terminal reports whether an instance in this state has exited (Stopped or Failed).
func (s State) Terminal() bool { return s == StateStopped || s == StateFailed }

// ExitCause is how a worker instance ended (ADR-0160).
type ExitCause string

const (
	// ExitUnknown means the instance has not ended, or its end could not be read.
	ExitUnknown ExitCause = ""
	// ExitByStop means Stop ended the instance, or ran after it ended.
	ExitByStop ExitCause = "stop"
	// ExitByCode means the process exited on its own with Exit.Code.
	ExitByCode ExitCause = "code"
	// ExitBySignal means a signal Stop did not send, Exit.Signal, ended the process.
	ExitBySignal ExitCause = "signal"
)

// Exit is how an instance ended; zero until it ends. Code 3 is a shim that cannot load its handler (ADR-0037).
type Exit struct {
	Cause  ExitCause
	Code   int
	Signal int
}

// Limits bounds a worker's resources (0 = unlimited).
type Limits struct {
	MemoryBytes int64
	CPUs        float64
}

// Mount is a host→container bind mount (ADR-0032). Container drivers (containerd) honor it;
// the process driver ignores it (no container filesystem). Used to deliver the function
// artifact read-only into the curated-image worker.
type Mount struct {
	Source   string // host path
	Target   string // container path
	ReadOnly bool
}

// WorkerSpec is the driver-independent request to run one function replica. The
// controller assembles it from Function/Revision/RuntimeClass (ADR-0003).
type WorkerSpec struct {
	Namespace v1alpha1.NamespaceName
	Name      v1alpha1.ObjectName
	OwnerKind v1alpha1.Kind // the kind whose reconciler created the worker; required (ADR-0152)
	// ServedKind is the kind its object is served as when OwnerKind is not it: an add-on object's kind (ADR-0342).
	ServedKind v1alpha1.Kind
	Revision   v1alpha1.ObjectName // the Revision this worker runs (ADR-0143); "" outside the Function lifecycle
	Replica    int
	Members    int               // the members a pool worker hosts (ADR-0046); 0 for a solo worker
	Image      string            // runtime image (containerd driver)
	Command    []string          // launch command / container args
	Env        map[string]string // typed-flat; no any
	Mounts     []Mount           // host→container bind mounts (container drivers; ADR-0032)
	Limits     Limits
	// EgressOnly, when non-nil (empty included), limits the worker's new outbound connections to TCP to these
	// endpoints (containerd; ADR-0269). nil means no fence.
	EgressOnly []netip.AddrPort
	// HostOnly admits new inbound connections to the worker only from loopback and funcd's bridge address
	// (containerd; ADR-0332 Decision 3).
	HostOnly bool
}

// Instance is the observed state of one worker.
type Instance struct {
	ID        InstanceID
	Namespace v1alpha1.NamespaceName
	Name      v1alpha1.ObjectName
	OwnerKind v1alpha1.Kind       // as created (ADR-0152)
	Revision  v1alpha1.ObjectName // as created (ADR-0143)
	Replica   int
	PID       int
	State     State
	IP        string // worker endpoint host: netns IP (containerd) or 127.0.0.1 (process driver, ADR-0030)
	Port      int    // worker HTTP port: the shim's listening port (ADR-0030); 0 until resolved
	CreatedAt time.Time
	StartedAt time.Time // the last successful Start; zero before the first (ADR-0183)
	Listened  bool      // wrote its port to FUNCD_PORTFILE since its last Start; stays true after it ends (ADR-0160)
	Report    string    // an engine's report file, read as untrusted, at most MaxReportBytes; "" for none (ADR-0276)
	Exit      Exit
}

// ReportFileEnv names the file in its boot dir to which an engine worker, of any owner kind but Function, writes its
// report; the containerd driver reads it into Instance.Report (ADR-0276).
const ReportFileEnv = "FUNCD_REPORTFILE"

// MaxReportBytes bounds how much of a report the runtime reads.
const MaxReportBytes = 1024

// Runtime is the worker port: create/start/stop/observe one function replica.
// Errors are api/fault; every method is ctx-first; the port imports no container
// library. Implementations are internal-plane only — functions never call them.
type Runtime interface {
	// Create makes a worker from spec without starting it. An empty spec.OwnerKind is fault.Invalid; an ID held by an
	// instance of another OwnerKind, even when that instance has exited, or on containerd by a leftover container
	// labelled with another kind, is fault.Conflict (ADR-0152).
	Create(ctx context.Context, spec WorkerSpec) (Instance, error)
	// Start runs the worker's process.
	Start(ctx context.Context, id InstanceID) error
	// Stop terminates the process (SIGTERM, then SIGKILL); it is idempotent.
	Stop(ctx context.Context, id InstanceID) error
	// Status returns the observed instance; fault.NotFound if unknown.
	Status(ctx context.Context, id InstanceID) (Instance, error)
	// Logs returns the current or last run's tail of stdout and stderr (ADR-0168), empty before the first Start, with an
	// ended run's last line: stdout's lines, then stderr's.
	Logs(ctx context.Context, id InstanceID) (io.ReadCloser, error)
	// Exec runs a command in the instance's context (best-effort in V1).
	Exec(ctx context.Context, id InstanceID, cmd []string) error
	// List returns the instances in a namespace.
	List(ctx context.Context, ns v1alpha1.NamespaceName) ([]Instance, error)
	// Remove forgets an instance after Stop has released it, with its per-instance files: Status then reports
	// fault.NotFound and List omits it. An instance Stop has not released — running, created, or exited on its own —
	// is fault.Conflict; an unknown one is a no-op (ADR-0143).
	Remove(ctx context.Context, id InstanceID) error
	// Close releases the driver's resources.
	Close() error
}

// LogCaptureFunc receives one instance's structured telemetry channel (ADR-0081 Path B): r yields
// the NDJSON records the runtime shim writes to its log channel. The composition root supplies it
// (wiring a funclog Pump); the implementation owns reading and closing r. spec identifies the
// instance whose logs these are.
type LogCaptureFunc func(spec WorkerSpec, r io.ReadCloser)

// LogCapturer is the OPTIONAL capability a runtime driver implements to deliver per-instance
// structured logs (ADR-0081). funcd sets the hook after building the funclog sink; a driver that
// does not implement it simply captures no Path B telemetry. Keeping it off the Runtime port keeps
// the port free of the observability concern (the port imports no observability package).
type LogCapturer interface {
	// SetLogCapture installs (or clears, with nil) the per-instance log-channel hook.
	SetLogCapture(LogCaptureFunc)
}

// OutputCaptureFunc receives one worker run's raw stdout and stderr (ADR-0168 Path A) before the worker writes. For a
// worker funcd stores it takes both Readers and reads them on its own goroutines, else none; it must not block.
type OutputCaptureFunc func(spec WorkerSpec, out *workerpipe.Output)

// OutputCapturer is the capability both drivers implement to hand funcd each run's raw output (ADR-0168). nil clears the
// hook; with no hook a run keeps only its tail.
type OutputCapturer interface {
	SetOutputCapture(OutputCaptureFunc)
}

// LimitEnforcer is a Runtime that enforces WorkerSpec.Limits (ADR-0291 Decision 1); a driver without it ignores them.
type LimitEnforcer interface {
	EnforcesLimits() bool
}

// LimitsFrom is the one mapping of a ResourceSpec's cpu and memory onto Limits (ADR-0291 Decision 2). A value that does
// not parse maps to 0, no limit: admission and the Function reconciler's gate refuse it before a worker is built.
func LimitsFrom(cpu, memory string) Limits {
	var l Limits
	if n, err := strconv.ParseFloat(strings.TrimSpace(cpu), 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && n > 0 {
		l.CPUs = n
	}
	if n, err := v1alpha1.ByteSize(strings.TrimSpace(memory)).Bytes(); err == nil {
		l.MemoryBytes = n
	}
	return l
}

// LimitWarner logs once per worker owner that its runtime leaves its limits unenforced (ADR-0291 Decision 1), for the
// Function reconciler and the provider runtime alike. The zero value is ready.
type LimitWarner struct{ seen sync.Map }

// Warn logs, once for owner, that rt ignores l: rt is no LimitEnforcer, and l sets a limit.
func (w *LimitWarner) Warn(ctx context.Context, logger *slog.Logger, rt Runtime, owner string, l Limits) {
	if l == (Limits{}) {
		return
	}
	if e, ok := rt.(LimitEnforcer); ok && e.EnforcesLimits() {
		return
	}
	if _, seen := w.seen.LoadOrStore(owner, true); !seen {
		logger.WarnContext(ctx, "the runtime does not enforce these CPU and memory limits", "owner", owner,
			"cpus", l.CPUs, "memoryBytes", l.MemoryBytes)
	}
}

// OwnerLister is a Runtime that lists the instances of one owner without observing the namespace's others. A driver that
// asks a container engine about each instance it lists implements it: funcd looks a Function's workers up on every call.
type OwnerLister interface {
	ListOwner(ctx context.Context, ns v1alpha1.NamespaceName, kind v1alpha1.Kind, name v1alpha1.ObjectName) ([]Instance, error)
}

// ListOwner returns the instances in ns that rt runs for the owner of that kind and name (ADR-0152).
func ListOwner(ctx context.Context, rt Runtime, ns v1alpha1.NamespaceName, kind v1alpha1.Kind, name v1alpha1.ObjectName) ([]Instance, error) {
	if l, ok := rt.(OwnerLister); ok {
		return l.ListOwner(ctx, ns, kind, name)
	}
	all, err := rt.List(ctx, ns)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(in Instance) bool { return in.OwnerKind != kind || in.Name != name }), nil
}

// StopGracer is a Runtime that reports its SIGTERM-to-SIGKILL grace, which Run's Shutdown bound counts (ADR-0277).
type StopGracer interface {
	StopGrace() time.Duration
}

// NewInstanceID builds the canonical id "<ns>/<name>/r<replica>", or "<ns>/<name>/<revision>/r<replica>" for a worker
// of a Revision, so two revisions of one replica can run at once (ADR-0143).
func NewInstanceID(ns v1alpha1.NamespaceName, name, revision v1alpha1.ObjectName, replica int) InstanceID {
	if revision == "" {
		return InstanceID(fmt.Sprintf("%s/%s/r%d", ns, name, replica))
	}
	return InstanceID(fmt.Sprintf("%s/%s/%s/r%d", ns, name, revision, replica))
}
