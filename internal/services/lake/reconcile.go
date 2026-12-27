package lake

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/auth"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/edge/router"
	"github.com/pyvvo/funcd/internal/provider"
	"github.com/pyvvo/funcd/internal/secrets"
	"github.com/pyvvo/funcd/internal/store"
)

// quackTokenEnvKey is the engine-env key the resolved shared Quack/engine token lives under (ADR-0086,
// resolved from spec.bindings.secret by engineEnv). On the Ready branch the lake PEP proxy (ADR-0137) swaps
// a per-caller token for THIS value before forwarding, so it is never handed to a caller.
const quackTokenEnvKey = "QUACK_TOKEN"

// Reconcile converges one Lake (ADR-0086 as reworked by ADR-0087). A present
// Lake is deployed as an add-on provider: the reconciler assembles a provider.ProviderSpec
// from its bindings (spec.bindings.blob → the ADR-0085 per-fn S3 keypair derived over the provider identity;
// spec.location → FUNCD_DUCKLAKE_CATALOG and FUNCD_DUCKLAKE_DATA_PATH; spec.bindings.secret/spec.bindings.config → the Quack token + engine
// config) and calls the provider-runtime's Converge — NO backing Function is materialized. It
// reflects the provider's readiness/address into status. A deleted Lake (NotFound) tears
// the engine down via provider.Teardown.
//
// The reconciler writes NO data — DuckDB does, out-of-process, through the F47 S3 surface. In-process
// the engine never reaches Ready (no real image / no probe answerer), which is expected: the live
// DuckDB scenarios run on the deferred node-gated lane.
func (r *Reconciler) Reconcile(ctx context.Context, req controller.Request) (controller.Result, error) {
	const op = "services.lake.Reconcile"
	ref := lakeRef{req.Namespace, req.Name}
	if !r.beginPass(ref) {
		return controller.Result{RequeueAfter: r.referentPoll}, nil
	}
	defer r.endPass(ref)
	obj, err := r.store.Get(ctx, req.GVK, req.Namespace, req.Name)
	if err != nil {
		if fault.KindOf(err) == fault.NotFound {
			return controller.Result{}, r.deleted(ctx, req.Namespace, req.Name)
		}
		return controller.Result{}, fault.Wrapf(err, fault.KindOf(err), op, "get lake")
	}
	cs, ok := obj.(*v1.Lake)
	if !ok {
		return controller.Result{}, fault.Internalf(op, "object %s/%s is not a Lake", req.Namespace, req.Name)
	}

	// ADR-0162: bind the listener on the recorded port before any branch writes the status, so every write records it.
	if r.proxy != nil {
		bound, moved, lerr := r.proxy.Listen(cs.Namespace, cs.Name, cs.Status.ProxyPort)
		switch {
		case errors.Is(lerr, syscall.EADDRNOTAVAIL):
			// The bridge address appears with the first container (ADR-0238): converge the engine, whose container
			// creates it, and bind on a later pass; the not-Ready requeue comes back within the engine poll.
			r.logger.DebugContext(ctx, "lake proxy waits for the bridge address", "lake", string(cs.Namespace)+"/"+string(cs.Name))
		case lerr != nil:
			return controller.Result{}, fault.Wrapf(lerr, fault.KindOf(lerr), op, "bind lake proxy listener %s/%s", cs.Namespace, cs.Name)
		default:
			if moved {
				r.logger.WarnContext(ctx, "lake proxy port is taken; bound a new one, so its consumers' URL changes",
					"lake", string(cs.Namespace)+"/"+string(cs.Name), "recorded", cs.Status.ProxyPort, "bound", bound)
			}
			cs.Status.ProxyPort = bound
		}
	}

	// ADR-0251: the declared Secrets hold their keys, and the Buckets and ConfigMaps defined by name are written with
	// this lake's marker, before any binding resolves.
	reason, msg, rerr := r.ensureRootEntries(ctx, cs)
	run, kept, rerr := r.prov.OrKept(ctx, &cs.ObjectMeta, nil, rerr)
	switch {
	case fault.KindOf(rerr) == fault.Unavailable: // a declared key that cannot be looked up for now
		return r.holdNotReady(ctx, cs, "BindingResolveFailed", rerr.Error(), r.referentPoll)
	case rerr != nil:
		return controller.Result{}, rerr
	case reason != "":
		return r.holdNotReady(ctx, cs, reason, msg, r.referentPoll)
	}

	// ADR-0121: spec.bindings.blob + spec.location (bucket, prefix) EXISTENCE is reconcile-time — a Lake
	// naming a not-yet-applied Bucket/prefix is admitted and held not-Ready (BucketNotFound) until it
	// resolves, then converges (this is the check the removed lake-blob-validity admission made). Fail-
	// closed: the engine's S3 reach is denied until the prefix exists and its owner is this Lake (PrefixNotOwned,
	// ADR-0312 Decision 7).
	refReason, refMsg, rberr := r.resolveBucketRefs(ctx, cs)
	if rberr != nil {
		return controller.Result{}, rberr
	}
	if refReason != "" {
		return r.holdNotReady(ctx, cs, refReason, refMsg, r.referentPoll)
	}

	// Resolve the engine env (the bindings ADR-0087 injects) BEFORE converging. A secret/config
	// resolution failure holds the service not-Ready (BindingResolveFailed), no engine running —
	// the same fail-closed posture the Function secret gate uses (ADR-0057) — but for a Store that
	// cannot be read for now, which stops no engine that runs (ADR-0379 Decision 11).
	var berr error
	if !kept {
		var env map[string]string
		env, berr = r.engineEnv(ctx, cs)
		run, kept, berr = r.prov.OrKept(ctx, &cs.ObjectMeta, env, berr)
	}
	if berr != nil {
		// No ConfigMap, Secret or Policy event reconciles a Lake, so a binding applied later, or a forbid lifted
		// (ADR-0321 Decision 5), is found only by a requeue.
		var requeue time.Duration
		if k := fault.KindOf(berr); k == fault.NotFound || k == fault.Forbidden || k == fault.Unavailable {
			requeue = r.referentPoll
		}
		return r.holdNotReady(ctx, cs, "BindingResolveFailed", berr.Error(), requeue)
	}

	// The engine reaches only its S3 gateway (ADR-0269): a fence holds addresses, so a gateway named by a hostname
	// leaves the Lake not Ready rather than unfenced.
	fence, ok := provider.EgressTo(r.s3Endpoint)
	if !ok {
		return r.holdNotReady(ctx, cs, "GatewayEndpointNotAnAddress",
			fmt.Sprintf("the S3 gateway endpoint %q is not an IP address and port, so the engine cannot be fenced", r.s3Endpoint), 0)
	}

	spec := provider.ProviderSpec{
		Ref:       provider.ProviderRef{Namespace: cs.Namespace, Name: cs.Name},
		Image:     r.imageFor(DuckDBRuntime),
		Port:      enginePort,
		Env:       run.Env,
		Readiness: provider.ReadinessProbe{Path: "/", ExpectStatus: 200},
		Replicas:  1, // pinned single writer (no scale-to-zero), ADR-0087
		Resources: provider.ResourceSpec{CPU: cs.Spec.Resources.CPU, Memory: cs.Spec.Resources.Memory},
		// The PROVIDER route stays nil: the lake's external edge is NOT the provider's engine route
		// (the provider gateway path is vestigial). On Ready the reconciler Ensures a node-private
		// lake PEP proxy (r.proxy) fronting this engine (ADR-0137, internal path) and — when
		// spec.ingress opts in (ADR-0138) — programs an external edge entry to that PROXY through the
		// edge-router aggregator (syncIngressRoute, below), never to the engine. The reconciler owns
		// that entry because the proxy URL is known only after Ensure (post-Converge).
		Route:      nil,
		EgressOnly: fence,
	}
	if r.scratchBytes > 0 {
		spec.Scratch = &provider.ScratchSpec{Path: scratchPath, SizeBytes: r.scratchBytes}
	}
	// The engine signs as Lake::"<ns>/<cs.Name>" (ADR-0175): its reads are its own spec.bindings.blob bindings, and it
	// writes a prefix only where the S3 PEP resolves it as that prefix's writer. Its pair is issued with the engine
	// (ADR-0270 Decision 5), and a fresh pair needs a fresh engine: Converge replaces one older than its renewal age.
	if r.derive != nil && len(cs.Spec.Bindings.Blob) > 0 {
		ns, name := string(cs.Namespace), string(cs.Name)
		spec.IssueEnv = func() map[string]string {
			access, secret := r.derive(v1.KindLake, ns, name)
			return map[string]string{"AWS_ACCESS_KEY_ID": access, "AWS_SECRET_ACCESS_KEY": secret}
		}
		if r.renewalAge != nil {
			spec.MaxAge = r.renewalAge(v1.KindLake, ns, name)
		}
	}

	st, cerr := r.prov.Converge(ctx, spec)
	if fault.KindOf(cerr) == fault.InsufficientStorage {
		// The free-space floor refused the engine's scratch before anything was allocated (ADR-0294): wait for space.
		return r.holdNotReady(ctx, cs, "ScratchSpaceLacking",
			"the data filesystem lacks the space for this Lake engine's scratch (lake.scratchSize)", r.enginePoll)
	}
	if cerr != nil {
		// An engine that cannot be (re)created is not Ready: write that before failing the pass, else the last Ready
		// status and the dead engine's endpoint outlive it (issue #104).
		st = provider.ProviderStatus{Reason: "EngineConvergeFailed"}
	} else {
		r.prov.Keep(spec.Ref, run)
	}

	// Reflect the provider status. status.Function is KEPT (ADR-0086 API shape) — repointed at the
	// engine identity, not a backing Function. status.Endpoint is the ingress path when exposed,
	// else the netns Address (the daemon's handle).
	cs.Status.Function = v1.ObjectName(engineName(string(cs.Name)))
	if st.Ready {
		// INTERNAL enforcement (ADR-0137): front the ready engine with a node-private lake PEP
		// proxy and publish the PROXY url as the endpoint — internal functions now inject the proxy
		// (which resolves a per-caller token → lake::query PEP → swaps to the shared engine token),
		// not the engine directly. The engine address (st.Address, a netns "host:port") is the proxy's
		// upstream. When no proxy is wired (in-memory/dev) the engine address is published as before.
		endpoint := st.Endpoint
		if endpoint == "" {
			endpoint = st.Address
		}
		var proxyURL string
		if r.proxy != nil && st.Address != "" {
			saveURL, serr := r.saveURL(st.Address)
			if serr != nil {
				return controller.Result{}, serr
			}
			purl, perr := r.proxy.Ensure(
				auth.EntityRef{Type: v1.KindLake, Namespace: cs.Namespace, Name: cs.Name},
				"http://"+st.Address, run.Env[quackTokenEnvKey], saveURL)
			if perr != nil {
				return controller.Result{}, fault.Wrapf(perr, fault.KindOf(perr), op, "ensure lake proxy %s/%s", cs.Namespace, cs.Name)
			}
			proxyURL = purl
			endpoint = purl
		}
		cs.Status.Endpoint = endpoint
		cs.Status.Phase, cs.Status.ObservedGeneration = v1.PhaseReady, run.Generation
		cs.Status.Conditions.Set(v1.Condition{Type: condReady, Status: v1.ConditionTrue, ObservedGeneration: run.Generation})
		r.setCatalogSaved(ctx, cs, st.Report)
		// ADR-0138: OPT-IN external edge exposure — program an edge entry to the PEP PROXY (proxyURL,
		// never the raw engine) when spec.ingress is set; clear it otherwise. Requires the proxy (the
		// entry's upstream); with no proxy wired (in-memory/dev) there is nothing external to expose.
		if rerr := r.syncIngressRoute(ctx, cs, proxyURL); rerr != nil {
			return controller.Result{}, rerr
		}
	} else {
		// Not Ready: retract any external edge entry and suspend the proxy, so neither forwards to an engine that is
		// not Ready (#716); the next Ready pass's Ensure retargets the proxy on the same URL.
		if rerr := r.syncIngressRoute(ctx, cs, ""); rerr != nil {
			return controller.Result{}, rerr
		}
		if r.proxy != nil {
			r.proxy.Suspend(cs.Namespace, cs.Name)
		}
		if st.Endpoint != "" {
			cs.Status.Endpoint = st.Endpoint
		} else {
			cs.Status.Endpoint = st.Address
		}
		// In-process the engine never reaches Ready (no real image) — Pending is expected; the live
		// engine comes up only on the node-gated lane.
		reason := st.Reason
		if reason == "" {
			reason = "EngineNotReady"
		}
		cs.Status.Phase, cs.Status.ObservedGeneration = v1.PhasePending, run.Generation
		cs.Status.Conditions.Set(v1.Condition{Type: condReady, Status: v1.ConditionFalse, Reason: reason, ObservedGeneration: run.Generation})
	}
	if _, uerr := r.store.Update(ctx, cs); uerr != nil {
		return controller.Result{}, retryOnConflict(uerr, op)
	}
	if cerr != nil {
		return controller.Result{}, fault.Wrapf(cerr, fault.KindOf(cerr), op, "converge provider engine %s/%s", cs.Namespace, cs.Name)
	}
	if st.Ready {
		// ADR-0251 Decision 4: the engine runs on the current ConfigMaps, so the ones it no longer reads go.
		if perr := r.pruneConfigMaps(ctx, cs); perr != nil {
			return controller.Result{}, perr
		}
	}
	if !st.Ready {
		// The engine is still starting (the container is up but its Quack endpoint isn't answering the
		// readiness probe yet) — re-converge + re-probe soon until Ready, the same re-poll the Function
		// reconciler does while a worker boots (ADR-0030). Without this the Lake would stay
		// Pending until an unrelated watch event, never auto-progressing to Ready.
		return controller.Result{RequeueAfter: r.enginePoll}, nil
	}
	if kept {
		return controller.Result{RequeueAfter: r.referentPoll}, nil // no event says that the Store is readable again
	}
	// ADR-0142: come back after the supervision period, so Converge recreates an engine that died with no write.
	return controller.Result{RequeueAfter: r.period}, nil
}

// deleted is the delete path: it retracts the external ingress edge entry (ADR-0138), releases the lake's PEP proxy
// listener (503, URL kept), tears the engine down, and closes the listener only once no Function binds the lake
// (ADR-0162 Decision 4). Every step is idempotent; a failed check keeps the listener and fails the pass.
func (r *Reconciler) deleted(ctx context.Context, ns v1.NamespaceName, name v1.ObjectName) error {
	const op = "services.lake.Reconcile"
	if r.routes != nil {
		if _, rerr := r.routes.Set(ctx, lakeRouteSource(ns, name), nil); rerr != nil {
			return fault.Wrapf(rerr, fault.KindOf(rerr), op, "retract lake ingress route %s/%s", ns, name)
		}
	}
	bound := false
	if r.proxy != nil {
		if _, bound = r.proxy.ProxyURL(ns, name); bound {
			r.proxy.Release(ns, name)
		}
	}
	if terr := r.prov.Teardown(ctx, provider.ProviderRef{Namespace: ns, Name: name}); terr != nil {
		return fault.Wrapf(terr, fault.KindOf(terr), op, "teardown provider engine %s/%s", ns, name)
	}
	if !bound {
		return nil
	}
	binds, berr := anyFunctionBinds(ctx, r.store, ns, name)
	if berr != nil {
		return berr
	}
	if !binds {
		r.proxy.Remove(ns, name)
	}
	return nil
}

// anyFunctionBinds reports whether a stored Function of ns binds lake name (ADR-0162 Decision 4): its spec.bindings.lake
// names it, or a worker of an earlier spec may still run, because its spec is unprocessed or it switches revisions.
// It reads the store on every call, uncached.
func anyFunctionBinds(ctx context.Context, st store.Store, ns v1.NamespaceName, name v1.ObjectName) (bool, error) {
	const op = "services.lake.anyFunctionBinds"
	list, err := st.List(ctx, v1.KindFunction.GVK(), store.ListOptions{Namespace: ns})
	if err != nil {
		return false, fault.Wrapf(err, fault.KindOf(err), op, "list functions in %q", ns)
	}
	for _, o := range list.Items {
		fn, ok := o.(*v1.Function)
		if !ok {
			continue
		}
		if fn.Status.ObservedGeneration != fn.Generation || fn.Status.DrainingRevision != "" ||
			(fn.Status.ServingRevision != "" && fn.Status.ServingRevision != fn.Status.CurrentRevision) {
			return true, nil
		}
		for _, b := range fn.Spec.Bindings.Lake {
			if b.Lake == name {
				return true, nil
			}
		}
	}
	return false, nil
}

// MapFunction re-runs the reconcile of every released lake listener in a changed Function's namespace, so the
// delete path closes it once the last Function that binds it goes (ADR-0162). It reads only the Manager; with no
// proxy wired it maps nothing.
func (r *Reconciler) MapFunction(_ context.Context, obj v1.Object) []controller.Request {
	if r.proxy == nil {
		return nil
	}
	ns := obj.GetObjectMeta().Namespace
	var reqs []controller.Request
	for _, name := range r.proxy.Released(ns) {
		reqs = append(reqs, controller.Request{GVK: v1.KindLake.GVK(), Namespace: ns, Name: name})
	}
	return reqs
}

// holdNotReady fails a gated Lake closed, as the Function gate stops its worker (ADR-0057): it retracts the
// external edge entry (ADR-0138), suspends the proxy consumers were injected with (its URL kept for the recovery),
// writes Pending with no endpoint, and stops the engine (issue #372).
func (r *Reconciler) holdNotReady(ctx context.Context, cs *v1.Lake, reason, message string, requeue time.Duration) (controller.Result, error) {
	const op = "services.lake.holdNotReady"
	if rerr := r.syncIngressRoute(ctx, cs, ""); rerr != nil {
		return controller.Result{}, rerr
	}
	if r.proxy != nil {
		r.proxy.Suspend(cs.Namespace, cs.Name)
	}
	setHeld(cs, reason, message)
	if _, uerr := r.store.Update(ctx, cs); uerr != nil {
		return controller.Result{}, retryOnConflict(uerr, op)
	}
	if terr := r.prov.Teardown(ctx, provider.ProviderRef{Namespace: cs.Namespace, Name: cs.Name}); terr != nil {
		return controller.Result{}, fault.Wrapf(terr, fault.KindOf(terr), op, "stop provider engine %s/%s", cs.Namespace, cs.Name)
	}
	return controller.Result{RequeueAfter: requeue}, nil
}

// setHeld is a held Lake's status: Pending, with no endpoint.
func setHeld(cs *v1.Lake, reason, message string) {
	cs.Status.Function = v1.ObjectName(engineName(string(cs.Name)))
	cs.Status.Endpoint = ""
	cs.Status.Phase, cs.Status.ObservedGeneration = v1.PhasePending, cs.Generation
	cs.Status.Conditions.Set(v1.Condition{Type: condReady, Status: v1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: cs.Generation})
}

// StopEngine stops Lake ns/name's engine and keeps its passes from touching it until release is called: an in-place
// Restore loads the Lake's files and catalog while none runs, so no engine answers from a catalog the load replaced or
// saves it over the copy, and the next engine reads the copy (ADR-0312 Decision 9, #1384). A pass already running ends
// first, and StopEngine returns only once the engine is gone, whatever its status write answers. The stop's saves get the
// hold's 503, so the runtime's grace bounds it, and the load overwrites whatever it left. The Lake's edge entry stays: the
// hold answers there with ADR-0290's 503, and after the lift the suspended proxy does, until the next engine is Ready.
func (r *Reconciler) StopEngine(ctx context.Context, ns v1.NamespaceName, name v1.ObjectName) (release func(), err error) {
	const op = "services.lake.StopEngine"
	ref := lakeRef{ns, name}
	r.passMu.Lock()
	r.stopping[ref]++
	for r.passing[ref] > 0 {
		r.passDone.Wait()
	}
	r.passMu.Unlock()
	release = sync.OnceFunc(func() {
		r.passMu.Lock()
		if r.stopping[ref]--; r.stopping[ref] == 0 {
			delete(r.stopping, ref)
		}
		r.passMu.Unlock()
	})
	if r.proxy != nil {
		r.proxy.Suspend(ns, name)
	}
	if err := r.markRestoring(ctx, ns, name); err != nil && fault.KindOf(err) != fault.NotFound {
		r.logger.WarnContext(ctx, "lake status not written for its restore; its engine stops all the same", "lake", string(ns)+"/"+string(name), "error", err)
	}
	if err := r.prov.Teardown(ctx, provider.ProviderRef{Namespace: ns, Name: name}); err != nil {
		release()
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "stop engine %s/%s", ns, name)
	}
	return release, nil
}

// maxRestoringWrites bounds StopEngine's status write; the engine stops whatever it answers.
const maxRestoringWrites = 3

// markRestoring holds a stopped Lake not Ready for its Restore. CatalogSaved goes: it speaks of a catalog the Restore
// replaces, and an engine with nothing to save reports nothing that would correct it. No pass writes while the Lake is
// marked, so only an apply can take the write from it, and it goes again.
func (r *Reconciler) markRestoring(ctx context.Context, ns v1.NamespaceName, name v1.ObjectName) error {
	const op = "services.lake.markRestoring"
	for attempt := 1; ; attempt++ {
		obj, err := r.store.Get(ctx, v1.KindLake.GVK(), ns, name)
		if err != nil {
			return err
		}
		cs, ok := obj.(*v1.Lake)
		if !ok {
			return fault.Internalf(op, "object %s/%s is not a Lake", ns, name)
		}
		cs.Status.Conditions = slices.DeleteFunc(cs.Status.Conditions, func(c v1.Condition) bool { return c.Type == condCatalogSaved })
		setHeld(cs, reasonRestoring, "an in-place Restore is loading this Lake; its engine comes back when the load ends")
		_, err = r.store.Update(ctx, cs)
		if fault.KindOf(err) != fault.Conflict || attempt == maxRestoringWrites {
			return err
		}
	}
}

// beginPass reports whether a pass may touch ref's engine, which StopEngine forbids; a true answer is paired with endPass.
func (r *Reconciler) beginPass(ref lakeRef) bool {
	r.passMu.Lock()
	defer r.passMu.Unlock()
	if r.stopping[ref] > 0 {
		return false
	}
	r.passing[ref]++
	return true
}

func (r *Reconciler) endPass(ref lakeRef) {
	r.passMu.Lock()
	if r.passing[ref]--; r.passing[ref] == 0 {
		delete(r.passing, ref)
	}
	r.passMu.Unlock()
	r.passDone.Broadcast()
}

// syncIngressRoute reconciles this lake's OPT-IN external edge entry (ADR-0138, ADR-0241). When spec.ingress
// is set AND a proxy URL is known (Ready + proxy wired), it Sets an edge-router entry, Disabled unless
// spec.ingress.enabled is true, at spec.ingress.path or /lake/<name>, whose Upstream is
// the PEP PROXY (http://<proxyURL>, never the engine) — served as an open reverse-proxy backend, since
// the proxy does its own lake::query PEP — and reports the aggregator's verdict as IngressReady
// (ADR-0176); a refused entry is not programmed while Ready and the engine stay as they are. Otherwise
// it clears the lake's edge source: IngressReady=False (LakeNotReady) when spec.ingress is set,
// no IngressReady when it is not. No-op when no aggregator is wired (the in-memory/dev path).
func (r *Reconciler) syncIngressRoute(ctx context.Context, cs *v1.Lake, proxyURL string) error {
	const op = "services.lake.syncIngressRoute"
	if r.routes == nil {
		return nil
	}
	src := lakeRouteSource(cs.Namespace, cs.Name)
	if cs.Spec.Ingress == nil || proxyURL == "" {
		if _, rerr := r.routes.Set(ctx, src, nil); rerr != nil {
			return fault.Wrapf(rerr, fault.KindOf(rerr), op, "clear lake ingress route %s", src)
		}
		if cs.Spec.Ingress == nil {
			cs.Status.Conditions = slices.DeleteFunc(cs.Status.Conditions, func(c v1.Condition) bool { return c.Type == condIngressReady })
		} else {
			cs.Status.Conditions.Set(v1.Condition{Type: condIngressReady, Status: v1.ConditionFalse, Reason: "LakeNotReady",
				Message: "the lake is not Ready or has no proxy URL"})
		}
		return nil
	}
	// ADR-0241 Decision 9: on only with enabled: true; otherwise the entry is Set with Enabled false, so it is Disabled.
	enabled := cs.Spec.Ingress.Enabled != nil && *cs.Spec.Ingress.Enabled
	entry := router.Entry{
		Namespace: cs.Namespace,
		Host:      cs.Spec.Ingress.Host,
		Auth:      v1.AuthOpen, // the PEP proxy authenticates the caller (Quack token); no funcd bearer at the edge
		Enabled:   &enabled,
		Rules: []router.CompiledRule{{
			Path:     v1.IngressPath(cs.Spec.Ingress, v1.KindLake, cs.Name),
			Upstream: "http://" + proxyURL, // the lake::query PEP proxy — external query authorized like internal
		}},
		Owner: router.Owner{Kind: v1.KindLake, Namespace: cs.Namespace, Name: cs.Name},
	}
	verdicts, rerr := r.routes.Set(ctx, src, []router.Entry{entry})
	if rerr != nil {
		return fault.Wrapf(rerr, fault.KindOf(rerr), op, "program lake ingress route %s", src)
	}
	if len(verdicts) != 1 {
		return fault.Internalf(op, "edge aggregator returned %d verdicts for 1 entry of %s", len(verdicts), src)
	}
	if v := verdicts[0]; v.Reason != "" {
		cs.Status.Conditions.Set(v1.Condition{Type: condIngressReady, Status: v1.ConditionFalse, Reason: v.Reason, Message: v.Message})
	} else {
		cs.Status.Conditions.Set(v1.Condition{Type: condIngressReady, Status: v1.ConditionTrue, Reason: "Programmed"})
	}
	return nil
}

// saves reports whether the engines serve the save endpoint the PEP proxy calls before it answers (ADR-0279): not
// with lake.saveInterval set, and not for engines with a local catalog.
func (r *Reconciler) saves() bool { return r.saveInterval == 0 && !r.localCatalog }

// saveURL is the save endpoint of the engine at address, a netns "host:port" (ADR-0279); "" when the engines serve
// none. An address it cannot read is fault.Internal: an engine without a watcher must not answer without a barrier.
func (r *Reconciler) saveURL(address string) (string, error) {
	if !r.saves() {
		return "", nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return "", fault.Wrapf(err, fault.Internal, "services.lake.saveURL", "the engine address %q", address)
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(savePort)) + "/save", nil
}

// engineEnv assembles the engine's environment (ADR-0087), but for its S3 key pair, issued with the engine
// (ProviderSpec.IssueEnv, ADR-0270): AWS_REGION/AWS_ENDPOINT_URL, FUNCD_DUCKLAKE_CATALOG (the catalog's s3:// key in
// the catalog store) and FUNCD_DUCKLAKE_DATA_PATH (its files' s3:// prefix, ADR-0293), FUNCD_QUACK_PORT,
// FUNCD_LAKE_SAVE_INTERVAL (lake.saveInterval, ADR-0274) or, without it,
// FUNCD_LAKE_SAVE_PORT (ADR-0279), and the resolved
// spec.bindings.secret (the Quack token) +
// spec.bindings.config (DUCKDB_*) Data keys. funcd's own keys win over bound data, so a bound ConfigMap or Secret
// cannot point the engine's S3 traffic or key pair elsewhere. A secret/config resolution failure is returned (the
// caller fails the service closed).
func (r *Reconciler) engineEnv(ctx context.Context, cs *v1.Lake) (map[string]string, error) {
	const op = "services.lake.engineEnv"
	own := map[string]string{
		"AWS_REGION":               "us-east-1",
		"FUNCD_QUACK_PORT":         strconv.Itoa(enginePort),
		"FUNCD_DUCKLAKE_CATALOG":   "s3://" + v1.LakeCatalogBucket + "/" + v1.LakeCatalogKey(cs.Spec.Location),
		"FUNCD_DUCKLAKE_DATA_PATH": fmt.Sprintf("s3://%s/%s/", cs.Spec.Location.Bucket, cs.Spec.Location.Prefix),
	}
	if r.s3Endpoint != "" {
		own["AWS_ENDPOINT_URL_S3"] = r.s3Endpoint
		own["AWS_ENDPOINT_URL"] = r.s3Endpoint
	}
	if r.saveInterval > 0 {
		own["FUNCD_LAKE_SAVE_INTERVAL"] = v1.Duration(r.saveInterval).String()
	}
	if r.catalogMax > 0 {
		own["FUNCD_LAKE_CATALOG_MAX_BYTES"] = strconv.FormatInt(r.catalogMax, 10) // the engine's spill limit (ADR-0294)
	}
	if r.saves() {
		own["FUNCD_LAKE_SAVE_PORT"] = strconv.Itoa(savePort)
	}

	// spec.bindings.config (ConfigMaps, non-sensitive) + spec.bindings.secret (Secrets, sensitive) → guarded engine
	// env, resolved through the shared provider helper (ADR-0092): config first, then secrets, each
	// dropping any reserved FUNCD_ key. Only the keys the engine reads pass (ADR-0087: QUACK_TOKEN, DUCKDB_*), so a
	// bound key cannot change how the engine's process starts or where it connects (HTTP_PROXY, PYTHONPATH, AWS_*);
	// DUCKDB_EXTENSION_DIRECTORY is the image's, so a binding cannot point the engine's LOAD elsewhere.
	// The engine's own keys above are laid over the result; its key pair is issued with the engine
	// (ProviderSpec.IssueEnv, ADR-0270).
	resolved, rerr := provider.ResolveEnv(ctx, provider.EnvDeps{
		Secrets: r.secrets,
		Store:   r.store,
		// The Lake asks secret::read for each Secret as itself (ADR-0321 Decision 5).
		Identity: func(ns v1.NamespaceName) auth.Identity {
			id := r.developerFor(ns)
			id.Principal = &auth.EntityRef{Type: v1.KindLake, Namespace: cs.Namespace, Name: cs.Name}
			return id
		},
		Logger: r.logger,
	}, cs.Namespace, cs.Spec.Bindings.Config, cs.Spec.Bindings.Secret)
	if rerr != nil {
		return nil, fault.Wrapf(rerr, fault.KindOf(rerr), op, "resolve provider env")
	}
	maps.DeleteFunc(resolved, func(k, _ string) bool {
		if k == "QUACK_TOKEN" || strings.HasPrefix(k, "DUCKDB_") && k != "DUCKDB_EXTENSION_DIRECTORY" {
			return false
		}
		r.logger.Warn("dropping a bound key the Lake engine does not read", "lake", cs.Name, "key", k)
		return true
	})
	env := make(map[string]string, len(own)+len(resolved))
	secrets.MergeEnvGuarded(env, resolved, r.logger)
	maps.Copy(env, own)
	return env, nil
}

// resolveBucketRefs enforces ADR-0121's reconcile-time existence for a Lake's data references:
// every spec.bindings.blob (bucket, prefix) AND spec.location (bucket, prefix) must name a Bucket prefix that exists
// in the namespace — the check the removed lake-blob-validity admission made synchronously — and spec.location's owner
// must be this Lake, a prefix with no owner counting as another's (ADR-0312 Decision 7). A miss returns the reason and a
// message; the caller holds the service not-Ready and re-reconciles.
func (r *Reconciler) resolveBucketRefs(ctx context.Context, cs *v1.Lake) (reason, message string, err error) {
	const op = "services.lake.resolveBucketRefs"
	bl, lerr := r.store.List(ctx, v1.KindBucket.GVK(), store.ListOptions{Namespace: cs.Namespace})
	if lerr != nil {
		return "", "", fault.Wrapf(lerr, fault.KindOf(lerr), op, "list buckets in %q", cs.Namespace)
	}
	prefixes := map[v1.ObjectName]map[string]v1.WorkloadRef{} // bucket name → its prefixes' owners
	for _, o := range bl.Items {
		b, ok := o.(*v1.Bucket)
		if !ok {
			continue
		}
		set := make(map[string]v1.WorkloadRef, len(b.Spec.Prefixes))
		for _, p := range b.Spec.Prefixes {
			set[p.Name] = p.Owner
		}
		prefixes[b.Name] = set
	}
	check := func(what string, bucket v1.ObjectName, prefix string) string {
		set, ok := prefixes[bucket]
		if !ok {
			return fmt.Sprintf("%s → bucket %q not found in namespace %q; waiting", what, bucket, cs.Namespace)
		}
		if _, ok := set[prefix]; !ok {
			return fmt.Sprintf("%s → prefix %q not found in bucket %q; waiting", what, prefix, bucket)
		}
		return ""
	}
	for _, bnd := range cs.Spec.Bindings.Blob {
		if msg := check(fmt.Sprintf("spec.bindings.blob[%s]", bnd.Alias), bnd.Bucket, bnd.Prefix); msg != "" {
			return "BucketNotFound", msg, nil
		}
	}
	loc := cs.Spec.Location
	if msg := check("spec.location", loc.Bucket, loc.Prefix); msg != "" {
		return "BucketNotFound", msg, nil
	}
	switch owner := prefixes[loc.Bucket][loc.Prefix]; {
	case owner.IsZero():
		return reasonPrefixNotOwned, fmt.Sprintf("spec.location → prefix %q of bucket %q has no owner: this Lake must own it", loc.Prefix, loc.Bucket), nil
	case owner != v1.LakeOwner(cs.Name):
		return reasonPrefixNotOwned, fmt.Sprintf("spec.location → prefix %q of bucket %q is owned by %s %q: this Lake must own it", loc.Prefix, loc.Bucket,
			owner.Kind, owner.Name), nil
	}
	return "", "", nil
}

// retryOnConflict swallows a store Conflict (re-reconciled on the next watch event), else wraps.
func retryOnConflict(err error, op string) error {
	if fault.KindOf(err) == fault.Conflict {
		return nil
	}
	return fault.Wrapf(err, fault.KindOf(err), op, "status write-back")
}

// setCatalogSaved sets the CatalogSaved condition from the engine's report (ADR-0276): True on "saved …", False on
// "failing since …". With no report, while an engine starts, or any other content, it keeps the value it had, so no
// replacement of the engine reads as a recovery. Each change is logged.
func (r *Reconciler) setCatalogSaved(ctx context.Context, cs *v1.Lake, report string) {
	c := v1.Condition{Type: condCatalogSaved, Message: report, ObservedGeneration: cs.Generation}
	switch {
	case strings.HasPrefix(report, "saved "):
		c.Status, c.Reason = v1.ConditionTrue, reasonSaved
	case strings.HasPrefix(report, "failing since "):
		c.Status, c.Reason = v1.ConditionFalse, reasonSavesFailing
	default:
		return
	}
	prev, had := cs.Status.Conditions.Get(condCatalogSaved)
	cs.Status.Conditions.Set(c)
	if had && prev.Status == c.Status {
		return
	}
	lake := string(cs.Namespace) + "/" + string(cs.Name)
	if c.Status == v1.ConditionFalse {
		r.logger.WarnContext(ctx, "lake catalog saves are failing", "lake", lake, "report", report)
		return
	}
	r.logger.InfoContext(ctx, "lake catalog saved", "lake", lake, "report", report)
}
