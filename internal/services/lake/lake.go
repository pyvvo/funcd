// Package lake is the Lake reconciler (ADR-0086 as reworked by ADR-0087, F48/F57):
// the ADR-0019 controller half of the DuckLake/DuckDB/Quack add-on provider. Its engine is NO
// longer a backing Function — it is deployed by the add-on-provider runtime (internal/provider,
// ADR-0087): the reconciler resolves the service's bindings (spec.bindings.blob → the ADR-0085 per-fn S3
// keypair derived over the provider identity; spec.location → FUNCD_DUCKLAKE_CATALOG and FUNCD_DUCKLAKE_DATA_PATH
// (ADR-0293); spec.bindings.secret/spec.bindings.config → the Quack token + engine config) into a provider.ProviderSpec and
// calls provider.Runtime.Converge. It reflects the provider's readiness/address into status and
// tears the engine down on delete. cgo never touches the daemon — DuckDB runs out-of-process in
// the curated image.
package lake

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/auth"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/edge/router"
	"github.com/pyvvo/funcd/internal/ownedstore"
	"github.com/pyvvo/funcd/internal/provider"
	"github.com/pyvvo/funcd/internal/secrets"
	"github.com/pyvvo/funcd/internal/store"
)

// DuckDBRuntime is the curated runtime name whose image the reconciler deploys the engine from
// (ADR-0086/0087 / ADR-0054 embedded-image set). ImageFor(DuckDBRuntime) → the real DuckDB 2.0.0 +
// ducklake/httpfs/quack image ref (node-built out-of-band; in-process the engine never reaches
// Ready, which is expected — the live engine comes up only on the node-gated lane).
const DuckDBRuntime = "duckdb"

// enginePort is the port the DuckDB/Quack engine binds in its netns (ADR-0086/0087): the Quack
// HTTP server. FUNCD_QUACK_PORT carries it to the shim.
const enginePort = 8080

// savePort is the port of the engine's save endpoint in its netns, which the PEP proxy calls before it answers
// (ADR-0279); FUNCD_LAKE_SAVE_PORT carries it to the shim when lake.saveInterval is unset.
const savePort = 8081

// condReady is the readiness condition the Lake reconciler raises (ADR-0086): True once
// the provider-runtime reports the engine Ready on its Quack HTTP probe. Every write stamps the generation it
// observed (ADR-0199 Decision 5).
const condReady = "Ready"

// condIngressReady reports whether the edge programs this lake's spec.ingress entry (ADR-0176): False names
// the aggregator's reason, or LakeNotReady while the lake has no proxy to expose.
const condIngressReady = v1.ConditionType("IngressReady")

// condCatalogSaved follows the engine's report of its catalog saves (ADR-0276): True with reasonSaved after a save,
// False with reasonSavesFailing while they fail. It never changes the phase, the proxy or the edge entry.
const (
	condCatalogSaved   = v1.ConditionType("CatalogSaved")
	reasonSaved        = "Saved"
	reasonSavesFailing = "SavesFailing"
)

// The reasons that hold a Lake not Ready with no engine (ADR-0312): an in-place Restore loads it (Decision 9), or
// spec.location is a prefix it does not own (Decision 7).
const (
	reasonRestoring      = "Restoring"
	reasonPrefixNotOwned = "PrefixNotOwned"
)

// SecretResolver resolves a service's bound Secret names → an env-var map for engine injection,
// PDP-authorized for id (ADR-0022/0057). The reconciler depends on this local seam (ADR-0002
// import discipline) — satisfied by *secrets.Resolver, wired in pkg/funcd. A nil resolver disables
// secret injection: a Lake that declares spec.bindings.secret then fails closed (not Ready).
type SecretResolver interface {
	ResolveEnv(ctx context.Context, id auth.Identity, ns v1.NamespaceName, names []string) (map[string]string, error)
}

// ReconcilerDeps configures the KindLake reconciler (ADR-0086/0087). Store + Provider are
// required; the rest tune the engine env (the bindings the ADR injects). When Derive/Secrets are
// nil the corresponding env is simply absent (in-memory/dev) — the engine still deploys but can't
// reach S3 / authenticate (it never reaches Ready in-process anyway).
type ReconcilerDeps struct {
	Store    store.Store
	Provider provider.Runtime
	Logger   *slog.Logger
	// Derive returns the deterministic per-(kind, ns, name) SigV4 keypair (ADR-0085, ADR-0175), derived
	// over the Lake identity (KindLake, ns, cs.Name). nil ⇒ no S3 keypair injected.
	// Same shape the Function reconciler's S3GatewayInjection.Derive carries.
	Derive func(kind v1.Kind, ns, name string) (access, secret string)
	// RenewalAge is the engine age at which its worker is replaced for a fresh key pair (ADR-0270); nil or 0 ⇒ never.
	RenewalAge func(kind v1.Kind, ns, name string) time.Duration
	// Secrets resolves spec.bindings.secret → env (the Quack token, ADR-0057). nil ⇒ a service declaring
	// spec.bindings.secret fails closed.
	Secrets SecretResolver
	// StoreKeys reports the keys a Store holds, for a declared one (ADR-0379 Decision 11); nil ⇒ no Store holds any.
	StoreKeys ownedstore.StoreKeys
	// DeveloperFor returns the PDP identity the secret reads are authorized as (ADR-0057). Defaulted
	// to the namespace-scoped developer identity when Secrets is set and this is nil.
	DeveloperFor func(ns v1.NamespaceName) auth.Identity
	// S3Endpoint is the sandbox-facing S3 URL injected as AWS_ENDPOINT_URL_S3 (ADR-0085). Empty ⇒
	// the var is unset.
	S3Endpoint string
	// ImageFor maps a curated runtime name → the engine image ref (ADR-0054). nil ⇒ a deterministic
	// fallback "funcd/runtime-<runtime>" is used.
	ImageFor func(runtime string) string
	// Proxy runs the per-Lake node-private lake PEP proxy (ADR-0137, ADR-0162): every pass Listens on
	// the recorded status.proxyPort, the Ready branch Ensures the proxy fronts the engine and publishes ITS url as
	// Status.Endpoint (internal functions inject the proxy, not the engine), a not-Ready pass Suspends it, and a
	// delete Releases it, closing it only once no Function binds the lake. nil ⇒ no internal PEP proxy (the
	// engine address is published directly, the pre-ADR-0137 posture) — kept nil-safe for the in-memory/unit path.
	Proxy ProxyManager
	// Routes contributes this lake's OPT-IN external ingress entry (source "lake/<ns>/<name>")
	// to the shared edge-router aggregator (ADR-0138). When spec.ingress is set and the lake is
	// Ready, the reconciler programs an edge entry whose Upstream is the PEP PROXY (never the engine);
	// cleared on not-Ready / delete. nil ⇒ no external exposure (the in-memory/dev path).
	Routes router.EntrySetter

	// SupervisionPeriod is the requeue of a Ready Lake (ADR-0142); 0 ⇒ controller.SupervisionPeriod.
	SupervisionPeriod time.Duration
	// ReferentPollInterval re-checks a service waiting for a Bucket or a binding (controller.referentPollInterval,
	// ADR-0163); EnginePollInterval re-checks an engine not answering its probe yet (lake.enginePollInterval),
	// bounded by SupervisionPeriod. 0 ⇒ 2s.
	ReferentPollInterval time.Duration
	EnginePollInterval   time.Duration
	// SaveInterval is how often every engine saves its catalog after a commit (lake.saveInterval, ADR-0274), set as
	// the engine's FUNCD_LAKE_SAVE_INTERVAL; 0 ⇒ none set: the engine serves its save endpoint on savePort, and the
	// PEP proxy holds each answer until a save covers it (ADR-0279).
	SaveInterval time.Duration
	// LocalCatalog: the engines keep their catalog in a local file and serve no save endpoint (funcdctl dev's process
	// engine, ADR-0125), so answers go out at once, with no barrier, whatever SaveInterval is (ADR-0279 Scope).
	LocalCatalog bool
	// ScratchBytes sizes each engine's scratch at scratchPath (lake.scratchSize, ADR-0294); 0 ⇒ none asked.
	// CatalogMaxBytes is lake.catalogMaxSize, set as FUNCD_LAKE_CATALOG_MAX_BYTES for the engine's spill limit; 0 ⇒
	// unset.
	ScratchBytes    int64
	CatalogMaxBytes int64
}

// scratchPath is where the engine keeps its catalog copy, its checkpoint copy and its spills (shim.py LOCAL_CATALOG,
// LOCAL_TMP), on a scratch of its own (ADR-0294).
const scratchPath = "/var/funcd/ducklake"

const defaultPollInterval = 2 * time.Second

// ProxyManager runs the per-Lake PEP proxies (ADR-0137); the gateway's Manager is the driver.
type ProxyManager interface {
	Listen(ns v1.NamespaceName, name v1.ObjectName, port int) (bound int, moved bool, err error)
	Ensure(lake auth.EntityRef, upstream, engineToken, saveURL string) (string, error)
	Suspend(ns v1.NamespaceName, name v1.ObjectName)
	ProxyURL(ns v1.NamespaceName, name v1.ObjectName) (string, bool)
	Release(ns v1.NamespaceName, name v1.ObjectName)
	Released(ns v1.NamespaceName) []v1.ObjectName
	Remove(ns v1.NamespaceName, name v1.ObjectName)
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Reconciler is the controller.Reconciler for KindLake (ADR-0086/0087): present ⇒
// assemble a provider.ProviderSpec + Converge the engine via the provider-runtime + reflect status;
// absent (deleted) ⇒ Teardown the engine.
type Reconciler struct {
	store        store.Store
	prov         *provider.Engines
	logger       *slog.Logger
	derive       func(kind v1.Kind, ns, name string) (access, secret string)
	renewalAge   func(kind v1.Kind, ns, name string) time.Duration
	secrets      SecretResolver
	storeKeys    ownedstore.StoreKeys
	developerFor func(ns v1.NamespaceName) auth.Identity
	s3Endpoint   string
	imageFor     func(string) string
	proxy        ProxyManager
	routes       router.EntrySetter
	period       time.Duration // steady-state requeue (ADR-0142)
	referentPoll time.Duration
	enginePoll   time.Duration
	saveInterval time.Duration
	localCatalog bool
	scratchBytes int64
	catalogMax   int64

	// passMu guards passing and stopping: StopEngine keeps a stopping Lake's passes from touching its engine, and passDone
	// tells it that the pass it waits for ended (ADR-0312 Decision 9).
	passMu   sync.Mutex
	passing  map[lakeRef]int
	stopping map[lakeRef]int
	passDone *sync.Cond
}

// lakeRef names one Lake of a namespace.
type lakeRef struct {
	ns   v1.NamespaceName
	name v1.ObjectName
}

// NewReconciler builds the Lake reconciler. Store + Provider are required.
func NewReconciler(d ReconcilerDeps) (*Reconciler, error) {
	const op = "services.lake.NewReconciler"
	switch {
	case d.Store == nil:
		return nil, fault.Invalidf(op, "store is required")
	case d.Provider == nil:
		return nil, fault.Invalidf(op, "provider runtime is required")
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	developerFor := d.DeveloperFor
	if d.Secrets != nil && developerFor == nil {
		developerFor = secrets.InjectorIdentity
	}
	imageFor := d.ImageFor
	if imageFor == nil {
		imageFor = func(rt string) string { return "funcd/runtime-" + rt }
	}
	period := d.SupervisionPeriod
	if period <= 0 {
		period = controller.SupervisionPeriod
	}
	logger = logger.With("component", "services.lake.reconciler")
	r := &Reconciler{
		store:        d.Store,
		storeKeys:    d.StoreKeys,
		prov:         provider.NewEngines(d.Provider, logger),
		logger:       logger,
		derive:       d.Derive,
		renewalAge:   d.RenewalAge,
		secrets:      d.Secrets,
		developerFor: developerFor,
		s3Endpoint:   d.S3Endpoint,
		imageFor:     imageFor,
		proxy:        d.Proxy,
		routes:       d.Routes,
		period:       period,
		referentPoll: orDefault(d.ReferentPollInterval, defaultPollInterval),
		enginePoll:   min(orDefault(d.EnginePollInterval, defaultPollInterval), period),
		saveInterval: d.SaveInterval,
		localCatalog: d.LocalCatalog,
		scratchBytes: d.ScratchBytes,
		catalogMax:   d.CatalogMaxBytes,
		passing:      map[lakeRef]int{},
		stopping:     map[lakeRef]int{},
	}
	r.passDone = sync.NewCond(&r.passMu)
	return r, nil
}

// lakeRouteSource is the lake's edge-aggregator source key (ADR-0138): its external ingress
// entry is one partition of the shared edge table, keyed "lake/<ns>/<name>" — disjoint from the
// Route reconciler's "routes" partition.
func lakeRouteSource(ns v1.NamespaceName, name v1.ObjectName) string {
	return "lake/" + string(ns) + "/" + string(name)
}

// engineName is the engine identity published in status.Function (kept from ADR-0086, repointed at
// the engine, not a backing Function): "<cs-name>-duckdb". Deterministic; the provider worker
// itself is named for the Lake (cs.Name), the provider identity.
func engineName(csName string) string { return csName + "-duckdb" }
