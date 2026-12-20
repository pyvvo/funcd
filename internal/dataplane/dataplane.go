// Package dataplane is the function-invocation data plane (ADR-0033): the HTTP handler
// that serves function traffic, separate from the control-plane API (ADR-0028).
//
// Front door (ADR-0110, F79): it first consults the edge Router — a compiled Route matcher —
// to resolve a request to a (namespace, function). On a hit it runs the existing activator hop
// (it resolves, it does not proxy — scale-to-zero is preserved). On a miss it falls back to the
// path form /function/<name>, in the namespace its host names (ADR-0240), else X-Funcd-Namespace, else
// "default": if the target namespace is `explicit` the request is 404ed BEFORE any activator call
// (default-deny ingress, no wake); otherwise it is served by name exactly as before. Internal fn-to-fn invoke (ADR-0064) reuses this
// same in-process handler but marks its context WithInternal, which bypasses the Route front door and
// the exposure gate — internal invocation is by name and is never gated (spoof-proof: the marker is a
// context value set in-process, unreachable from the public listener).
package dataplane

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/activator"
	"github.com/pyvvo/funcd/internal/edge"
	"github.com/pyvvo/funcd/internal/edge/authn"
	"github.com/pyvvo/funcd/internal/edge/limit"
	"github.com/pyvvo/funcd/internal/edge/observ"
	"github.com/pyvvo/funcd/internal/edge/oidc"
	"github.com/pyvvo/funcd/internal/edge/router"
	"github.com/pyvvo/funcd/internal/edge/static"
	"github.com/pyvvo/funcd/internal/invoke"
	"github.com/pyvvo/funcd/internal/network/egress"
	"github.com/pyvvo/funcd/internal/platform/hold"
	"github.com/pyvvo/funcd/internal/platform/httpx"
	"github.com/pyvvo/funcd/internal/platform/pathx"
	"github.com/pyvvo/funcd/internal/store"
)

// internalKey marks a request context as originating from an internal caller.
type internalKey struct{}

// WithInternal marks ctx as an internal (fn-to-fn, ADR-0064) invocation so the exposure gate is
// bypassed — internal invocation is never gated by a namespace's exposure mode (ADR-0110). It is a
// context value set only in-process by the worker-node local API broker; an external request on the
// public listener gets a fresh context and can never spoof it.
func WithInternal(ctx context.Context) context.Context {
	return context.WithValue(ctx, internalKey{}, true)
}

func isInternal(ctx context.Context) bool { v, _ := ctx.Value(internalKey{}).(bool); return v }

// pathPrefix is the function-invocation route prefix: /function/<name>[/...].
const pathPrefix = "/function/"

// namespaceHeader carries the target namespace; absent → the default namespace.
const namespaceHeader = "X-Funcd-Namespace"

// Server serves function-invocation traffic through the activator.
type Server struct {
	store     store.Store
	activator *activator.Activator
	router    router.Router
	// baseDomain is server.baseDomain: a public /function request on a host under it names that host's namespace
	// (ADR-0240 Decision 6).
	baseDomain string
	enforcer   *authn.Enforcer
	static     *static.Handler
	logger     *slog.Logger
	transport  *http.Transport // the Upstream routes' connection pool, shared by every request
	// held is the namespace hold the upstream path asks (ADR-0290); hold.NeverCall without WithCallGate.
	held hold.CallGate
	// chain is the invokePlugin chain every function call runs (ADR-0302).
	chain *invoke.Chain
	// signIn is the edge's sign-in (ADR-0335); nil answers 503 to an oidc stance and 404 under /.auth/.
	signIn OIDCGate
	// bridge is funcd's address on the container bridge, where callers names each caller by its source address
	// (ADR-0353 Decision 3); with callers nil no request is pinned.
	bridge  netip.Addr
	callers egress.WorkerIndex
}

// OIDCGate is the edge's sign-in (ADR-0335): Serve answers a call on an oidc stance, or returns true for it to go on
// signed in or allowed; Auth answers a path under /.auth/; FreshSignIn answers /.auth/login with the stance of its
// return path (ADR-0378).
type OIDCGate interface {
	Serve(w http.ResponseWriter, r *http.Request, ns v1.NamespaceName, a router.OIDCAuth) bool
	Auth(w http.ResponseWriter, r *http.Request)
	FreshSignIn(w http.ResponseWriter, r *http.Request, ns v1.NamespaceName, a router.OIDCAuth, returnTo string)
}

// WithOIDC makes the data plane sign callers in with g on an oidc stance (ADR-0335).
func WithOIDC(g OIDCGate) Option { return func(s *Server) { s.signIn = g } }

// Option configures Handler.
type Option func(*Server)

// WithCallGate makes the data plane refuse calls into a namespace that g holds (ADR-0290).
func WithCallGate(g hold.CallGate) Option { return func(s *Server) { s.held = g } }

// WithBridgeCallers makes the data plane serve a request whose local address is bridge, funcd's address on the container
// bridge, only what it resolves to its caller's namespace; the caller is the principal callers names for the request's
// source address, and a source it does not name gets 403 (ADR-0353 Decisions 3 and 4).
func WithBridgeCallers(bridge netip.Addr, callers egress.WorkerIndex) Option {
	return func(s *Server) { s.bridge, s.callers = bridge.Unmap(), callers }
}

// WithChain makes the data plane run ch on every function call (ADR-0302). Without it, Handler builds the built-in
// chain from its own arguments.
func WithChain(ch *invoke.Chain) Option { return func(s *Server) { s.chain = ch } }

// heldRetryAfter is the Retry-After, in seconds, of a call refused by a namespace hold (ADR-0290 Decision 2).
const heldRetryAfter = "30"

// Handler builds the data-plane HTTP handler. The activator is the sole serving path;
// gateway.Handler() is not mounted here (ADR-0033). rtr is the F79 edge router (may be nil, in
// which case only the /function/<name> path is served — implicit-only, pre-F79 behavior). enf is the
// F77 edge authn PEP (may be nil ⇒ no enforcement for `open`; an `authenticated` stance fails closed).
// lim is the key: function rate step (may be nil ⇒ no per-target check, ADR-0164).
// stat is the F82 static-asset handler (may be nil ⇒ a static Route match 404s). defaultTimeout is
// invoke.defaultTimeout, the response deadline of an external invoke whose Function sets no spec.timeout
// (≤ 0 ⇒ v1.DefaultInvokeTimeout, ADR-0151). What a 5xx's detail leaves out goes to logger (fault.LogCauses).
func Handler(st store.Store, act *activator.Activator, rtr router.Router, baseDomain string, enf *authn.Enforcer,
	lim *limit.TargetLimiter, stat *static.Handler, defaultTimeout time.Duration, logger *slog.Logger,
	opts ...Option) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		store: st, activator: act, router: rtr, baseDomain: baseDomain, enforcer: enf, static: stat, logger: logger.With("component", "dataplane"),
		transport: httpx.NodeTransport(), held: hold.NeverCall,
	}
	for _, o := range opts {
		o(s)
	}
	if s.chain == nil {
		s.chain = invoke.NewChain(Plugins(enf, lim, s.held, defaultTimeout)...)
	}
	return fault.LogCauses(s.logger)(s)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const op = "dataplane.ServeHTTP"
	received := time.Now() // an external invoke's response deadline counts from here (ADR-0151)

	// Internal fn-to-fn invoke (ADR-0064) is addressed by name and is NEVER gated or re-routed by
	// exposure (ADR-0110): it skips the Route front door entirely and serves the /function/<name> form.
	internal := isInternal(r.Context())
	// ADR-0335 Decision 8: only the edge's sign-in sets the principal headers, on every way in.
	oidc.Strip(r.Header)
	pinned, ok := s.pin(w, r, internal)
	if !ok {
		return
	}
	// ADR-0335 Decision 3: /.auth/ is funcd's on every host, answered before the Route match.
	if !internal && v1.UnderAuthPath(r.URL.Path) {
		if s.signIn == nil {
			fault.WriteProblem(w, fault.NotFoundf(op, "no route for %q", r.URL.Path))
			return
		}
		if r.URL.Path == oidc.LoginPath {
			s.freshSignIn(w, r, pinned)
			return
		}
		if pinned != "" {
			r = r.WithContext(oidc.WithCallerNamespace(r.Context(), pinned))
		}
		s.signIn.Auth(w, r)
		return
	}
	// ADR-0240 Decision 6, ADR-0241 Decision 4: on a public host that names a namespace, a request under /function
	// goes by name in that namespace unless the rule it matches lies under /function and is that namespace's, so
	// a / rule, such as an SPA's, never takes it.
	var hostNS v1.NamespaceName
	if !internal && router.IsFunctionPath(r.URL.Path) {
		hostNS = router.NamespaceOfHost(r.Host, s.baseDomain)
	}

	// Front door: try the Route matcher first (both exposure modes) — public requests only.
	if s.router != nil && !internal {
		if m, ok := s.router.Resolve(r.Host, r.URL.Path, r.Method); ok && (hostNS == "" || m.Namespace == hostNS && router.IsFunctionPath(m.Path)) {
			if pinned != "" && m.Namespace != pinned {
				fault.WriteProblem(w, outside())
				return
			}
			if m.Refused != "" {
				// ADR-0335 Decision 10: a refused oidc entry keeps its claims and fails closed.
				fault.WriteProblem(w, fault.Unavailablef(op, "the route of this path cannot sign callers in: %s", m.Refused))
				return
			}
			if m.Static != nil {
				// Static backend (ADR-0120, F82): serve the Bucket prefix directly — no activator hop.
				s.serveStatic(w, r, m, op)
				return
			}
			if m.Upstream != "" {
				// Node-private upstream backend (ADR-0138): reverse-proxy to an in-daemon target (the
				// Lake's lake::query PEP proxy, an add-on's engine). No activator hop, no Function resolve. The
				// upstream does its OWN authz, so the edge honors the entry's own stance (open for a lake, open or oidc
				// for an add-on object) and never the namespace's (ADR-0332 Decision 5).
				if m.OIDC != nil && !s.admitOIDC(w, r, m.Namespace, m.OIDC) {
					return
				}
				s.serveUpstream(w, r, m, op)
				return
			}
			stance, signIn, err := s.authStance(r, m.Auth, m.OIDC, m.Namespace)
			if err != nil {
				fault.WriteProblem(w, err)
				return
			}
			if signIn != nil && !s.admitOIDC(w, r, m.Namespace, signIn) {
				return
			}
			s.serveFunction(w, r, m.Namespace, m.Function, stripMatched(r.URL.Path, m.StripPrefix), stance, internal, received, op, nil)
			return
		}
	}

	// The /function/<name> path form.
	name, rest, ok := parseFunctionPath(r.URL.Path)
	if !ok {
		fault.WriteProblem(w, fault.NotFoundf(op, "no route for %q", r.URL.Path))
		return
	}
	ns := hostNS
	if ns == "" {
		ns = v1.NamespaceName(r.Header.Get(namespaceHeader))
	}
	if ns == "" {
		ns = "default"
	}
	if pinned != "" && ns != pinned {
		fault.WriteProblem(w, outside())
		return
	}
	if internal {
		s.serveFunction(w, r, ns, v1.ObjectName(name), rest, "", true, received, op, nil)
		return
	}
	s.serveByName(w, r, ns, v1.ObjectName(name), rest, hostNS == "" && ns != "default", received, op)
}

// freshSignIn answers /.auth/login (ADR-0378 Decision 1): the sign-in of the entry that its return path matches on the
// host, as a request to that path takes it, signs the person in again; a path with no oidc stance gets 404, and a pinned
// caller only a stance of its namespace (ADR-0353 Decision 4).
func (s *Server) freshSignIn(w http.ResponseWriter, r *http.Request, pinned v1.NamespaceName) {
	const op = "dataplane.freshSignIn"
	returnTo := oidc.ReturnPath(r.URL.Query().Get("return"))
	path, _, _ := strings.Cut(returnTo, "?")
	ns, a, err := s.stanceOf(r, path)
	switch {
	case err != nil:
		fault.WriteProblem(w, err)
	case a == nil:
		fault.WriteProblem(w, fault.NotFoundf(op, "no sign-in on %q", path))
	case pinned != "" && ns != pinned:
		fault.WriteProblem(w, outside())
	default:
		s.signIn.FreshSignIn(w, r, ns, *a, returnTo)
	}
}

// stanceOf is the namespace and the sign-in of the entry that path matches on r's host, as ServeHTTP resolves them
// (ADR-0335 Decision 2): a Route's entry, whose add-on engine takes its own stance, else a Function served by name; the
// sign-in is nil when the path asks for none.
func (s *Server) stanceOf(r *http.Request, path string) (v1.NamespaceName, *router.OIDCAuth, error) {
	var hostNS v1.NamespaceName
	if router.IsFunctionPath(path) {
		hostNS = router.NamespaceOfHost(r.Host, s.baseDomain)
	}
	if s.router != nil {
		if m, ok := s.router.Resolve(r.Host, path, http.MethodGet); ok && (hostNS == "" || m.Namespace == hostNS && router.IsFunctionPath(m.Path)) {
			if m.Refused != "" {
				return "", nil, fault.Unavailablef("dataplane.stanceOf", "the route of this path cannot sign callers in: %s", m.Refused)
			}
			if m.Upstream != "" {
				return m.Namespace, m.OIDC, nil
			}
			_, a, err := s.authStance(r, m.Auth, m.OIDC, m.Namespace)
			return m.Namespace, a, err
		}
	}
	name, _, ok := parseFunctionPath(path)
	if !ok {
		return "", nil, nil
	}
	ns := cmp.Or(hostNS, v1.NamespaceName(r.Header.Get(namespaceHeader)), "default")
	obj, err := s.store.Get(context.WithoutCancel(r.Context()), v1.KindFunction.GVK(), ns, v1.ObjectName(name))
	if err != nil && fault.KindOf(err) != fault.NotFound {
		return "", nil, fault.Wrapf(err, fault.KindOf(err), "dataplane.stanceOf", "function %s/%s", ns, name)
	}
	fn, _ := obj.(*v1.Function)
	served, err := s.servedByName(r, fn)
	if err != nil {
		return "", nil, err
	}
	var own v1.AuthMode
	var ownOIDC *router.OIDCAuth
	if served {
		own, ownOIDC = fn.Spec.Ingress.AuthMode(), router.OIDCOf(fn.Spec.Ingress.Stance())
	}
	_, a, err := s.authStance(r, own, ownOIDC, ns)
	return ns, a, err
}

// asClient makes r come from its client address, which a trusted proxy may have named (ADR-0354 Decisions 2 and 4): the
// reverse proxy to a worker or an upstream entry writes X-Forwarded-For from RemoteAddr, so the backend gets the client
// address alone, and the caller's own forwarding headers are dropped before it.
func asClient(r *http.Request) {
	client := edge.ClientOf(r)
	if !client.IsValid() {
		return
	}
	_, port, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		port = "0"
	}
	r.RemoteAddr = net.JoinHostPort(client.String(), port)
}

// outside refuses a pinned caller a request of another namespace, naming none (ADR-0353 Decision 4).
func outside() error { return fault.Forbiddenf("dataplane.pin", "outside the caller's namespace") }

// pin is the namespace that a request on the bridge address is served in, its caller's (ADR-0353 Decisions 3 and 4), and
// "" for any other request. It answers 403 and returns false for a caller that callers does not name, and for one whose
// X-Funcd-Namespace names another namespace, on any host.
func (s *Server) pin(w http.ResponseWriter, r *http.Request, internal bool) (v1.NamespaceName, bool) {
	if local := localAddr(r); internal || s.callers == nil || !local.IsValid() || local != s.bridge {
		return "", true
	}
	src, err := netip.ParseAddrPort(r.RemoteAddr)
	ref, known := s.callers.Lookup(src.Addr().Unmap())
	if err != nil || !known {
		fault.WriteProblem(w, fault.Forbiddenf("dataplane.pin", "the caller on funcd's bridge address is no workload funcd knows"))
		return "", false
	}
	if h := r.Header.Values(namespaceHeader); len(h) > 0 && (len(h) != 1 || v1.NamespaceName(h[0]) != ref.Namespace) {
		fault.WriteProblem(w, outside())
		return "", false
	}
	return ref.Namespace, true
}

// localAddr is the address the request came in on; invalid when the listener set none.
func localAddr(r *http.Request) netip.Addr {
	a, _ := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if a == nil {
		return netip.Addr{}
	}
	return a.AddrPort().Addr().Unmap()
}

// serveByName serves a public call at a Function's default address (ADR-0241 Decision 4). It reads the Function
// first: one that is missing, off, or has an address of its own gets the namespace stance's PEP and then 404, so
// in an authenticated namespace an anonymous caller cannot tell names apart and nothing wakes. One that is on gets
// the PEP with its ingress.auth, else the namespace default. Like namespaceSpec's, this read takes a context that
// cannot end. byHeader is a namespace that X-Funcd-Namespace chose rather than the host: a navigation there that
// would be redirected to sign in gets 401, since the host's callback may be registered nowhere (ADR-0335 Decision 2).
func (s *Server) serveByName(w http.ResponseWriter, r *http.Request, ns v1.NamespaceName, name v1.ObjectName, rest string,
	byHeader bool, received time.Time, op string) {
	obj, err := s.store.Get(context.WithoutCancel(r.Context()), v1.KindFunction.GVK(), ns, name)
	if err != nil && fault.KindOf(err) != fault.NotFound {
		fault.WriteProblem(w, fault.Wrapf(err, fault.KindOf(err), op, "function %s/%s", ns, name))
		return
	}
	fn, _ := obj.(*v1.Function)
	served, err := s.servedByName(r, fn)
	if err != nil {
		fault.WriteProblem(w, err)
		return
	}
	var own v1.AuthMode
	var ownOIDC *router.OIDCAuth
	if served {
		own, ownOIDC = fn.Spec.Ingress.AuthMode(), router.OIDCOf(fn.Spec.Ingress.Stance())
	}
	stance, signIn, err := s.authStance(r, own, ownOIDC, ns)
	if err != nil {
		fault.WriteProblem(w, err)
		return
	}
	if signIn != nil && byHeader && signIn.Unauthenticated != v1.Unauthenticated401 && signIn.Unauthenticated != v1.UnauthenticatedAllow {
		a := *signIn
		a.Unauthenticated = v1.Unauthenticated401
		signIn = &a
	}
	if signIn != nil && !s.admitOIDC(w, r, ns, signIn) {
		return
	}
	if !served {
		c := newCall(r, ns, name, rest, stance, false, received)
		c.Function = fn
		if rf := s.chain.Admit(r.Context(), c); rf != nil {
			rf.WriteAnswer(w)
			return
		}
		fault.WriteProblem(w, fault.NotFoundf(op, "function %s/%s is not exposed by name", ns, name))
		return
	}
	s.serveFunction(w, r, ns, name, rest, stance, false, received, op, fn)
}

// servedByName reports whether a Function answers at its default address: it exists, its ingress is on (enabled, else
// its namespace's mode) and names no host or path, which a Route the Function owns serves instead.
func (s *Server) servedByName(r *http.Request, fn *v1.Function) (bool, error) {
	if fn == nil {
		return false, nil
	}
	if ing := fn.Spec.Ingress; ing != nil && (ing.Host != "" || ing.Path != "") {
		return false, nil
	}
	mode, err := s.exposureMode(r, fn.Namespace)
	if err != nil {
		return false, err
	}
	return fn.Spec.Ingress.EnabledIn(mode), nil
}

// serveFunction runs the call's invokePlugin chain around the activator hop (ADR-0302 Decision 3): Admit, the Function
// read unless fn is the Function already read (the by-name form), the observ label, Before, then the activator, whose
// answer hook runs After. The PEP runs at Admit, before store.Get (no function-enumeration oracle) and before the
// activator (no wake); an internal fn-to-fn call (ADR-0064) is never edge-gated, so no Admit plugin applies to it.
// remainder is the function-relative path: the matched prefix already stripped for a Route hit, the /function/<name>
// remainder for the path form.
func (s *Server) serveFunction(w http.ResponseWriter, r *http.Request, ns v1.NamespaceName, name v1.ObjectName, remainder string,
	stance v1.AuthMode, internal bool, received time.Time, op string, fn *v1.Function) {
	if remainder == "" {
		remainder = "/"
	}
	c := newCall(r, ns, name, remainder, stance, internal, received)
	c.Function = fn
	if rf := s.chain.Admit(r.Context(), c); rf != nil {
		rf.WriteAnswer(w)
		return
	}
	if c.Function == nil {
		obj, err := s.store.Get(r.Context(), v1.KindFunction.GVK(), ns, name)
		if err != nil {
			fault.WriteProblem(w, fault.Wrapf(err, fault.KindOf(err), op, "function %s/%s", ns, name))
			return
		}
		c.Function, _ = obj.(*v1.Function)
	}
	// Fill the F76 observability holder (if any) only once the function exists, so the metric/log
	// label is correct for a Route hit and stays "-" for a 404 or a PEP reject — a client-chosen
	// name never becomes a metric series (ADR-0114 §1).
	if t, ok := observ.TargetFrom(r.Context()); ok {
		t.Namespace, t.Function = string(ns), string(name)
	}
	if rf := s.chain.Before(r.Context(), c); rf != nil {
		rf.WriteAnswer(w)
		return
	}
	// The remainder is relative to the function's upstream: a solo shim serves POST /, and a pooled
	// function's upstream carries the /function/<name> its pool worker routes by (ADR-0046), set by
	// the reconciler, which decides whether the function is pooled.
	out := c.Request
	out.URL.Path = remainder
	oidc.DropCookies(out) // funcd's sign-in cookies reach no backend (ADR-0335 Decision 8)
	if !internal {
		for _, name := range [...]string{"X-Forwarded-For", "Forwarded", "X-Real-IP"} {
			out.Header.Del(name)
		}
		asClient(out)
	}
	out = activator.WithFunction(out, c.Target)
	out = activator.WithAnswerCheck(out, func(res *http.Response) error {
		if rf := s.chain.After(r.Context(), c, invoke.NewAnswer(res)); rf != nil {
			return rf
		}
		return nil // a nil *Refusal is not a nil error
	})
	s.activator.ServeHTTP(w, out)
}

// newCall is the Call of one function call through the data plane, on a clone of the inbound request, so a plugin
// that edits the worker's request never edits the caller's.
func newCall(r *http.Request, ns v1.NamespaceName, name v1.ObjectName, remainder string, stance v1.AuthMode,
	internal bool, received time.Time) *invoke.Call {
	caller := invoke.External
	if internal {
		caller = invoke.FnToFn
	}
	return &invoke.Call{Caller: caller, Target: activator.FunctionRef{Namespace: ns, Name: name}, Stance: stance,
		Remainder: remainder, Received: received, Request: r.Clone(r.Context())}
}

// heldError refuses a call into ns while m holds it (ADR-0290 Decision 2). It names the hold, so the Function path
// returns it only after the caller's authentication.
func heldError(op string, ns v1.NamespaceName, m hold.Marker) error {
	if m.Reason == hold.ReasonRestore {
		return fault.Unavailablef(op, "namespace %s is held while Restore %s loads it since %s", ns, m.Restore, m.Since)
	}
	return fault.Unavailablef(op, "namespace %s is held for its data since %s: calls resume after funcdctl hold release --namespace %s",
		ns, m.Since, ns)
}

// refuseHeld sets Retry-After before the problem body, as the edge limiter does (ADR-0112 §2).
func refuseHeld(w http.ResponseWriter, err error) {
	w.Header().Set("Retry-After", heldRetryAfter)
	fault.WriteProblem(w, err)
}

// serveStatic serves a static Bucket-prefix backend (ADR-0120, F82). It resolves the auth stance
// with the §4 public-vs-authenticated precedence (an explicit `authenticated` wins; `public: true`
// otherwise relaxes an unset/default stance to `open` — public NEVER silently opens an explicit
// authenticated site), enforces the PEP BEFORE any byte is read (namespace-scope authz, no function
// to name), fills the F76 observ Target (function label carries the bucket — an intentional V1
// overload), and dispatches to the static handler with the stripped remainder — no activator hop.
func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request, m router.Match, op string) {
	ns := m.Namespace
	stance, signIn, err := s.authStance(r, m.Auth, m.OIDC, ns)
	if err != nil {
		fault.WriteProblem(w, err)
		return
	}
	if signIn != nil && !s.admitOIDC(w, r, ns, signIn) {
		return
	}
	// Fill the F76 observability holder with (ns, bucket) — the function label is overloaded with the
	// bucket name for a static route (a distinct backend/kind label is a named follow-on, ADR-0120 §5).
	if t, ok := observ.TargetFrom(r.Context()); ok {
		t.Namespace, t.Function = string(ns), string(m.Static.Bucket)
	}
	// Enforce reject-before-read: the PEP runs before any blob Get (no existence oracle, mirroring
	// ADR-0113). A static route has no function, so authz is namespace-scoped (FunctionRef{Namespace: ns}).
	if s.enforcer != nil {
		if err := s.enforcer.Enforce(r.Context(), r, activator.FunctionRef{Namespace: ns}, stance); err != nil {
			fault.WriteProblem(w, err)
			return
		}
	} else if stance == v1.AuthAuthenticated {
		fault.WriteProblem(w, fault.Unauthorizedf(op, "authentication required but no authenticator is configured"))
		return
	}
	if s.static == nil {
		fault.WriteProblem(w, fault.NotFoundf(op, "static serving is not configured"))
		return
	}
	s.static.Serve(w, r, ns, m.Static, stripMatched(r.URL.Path, m.StripPrefix))
}

// serveUpstream reverse-proxies a matched request to a node-private in-daemon upstream (ADR-0138) —
// the Lake's lake::query PEP proxy. The matched rule prefix is stripped so the upstream
// is addressed at its own root, mirroring the gateway's PathPrefix strip. Streaming-native
// (httputil.ReverseProxy). The upstream is trusted (set only by an in-daemon reconciler, never a user
// Route) and does its own authz, so no edge PEP runs here. A malformed or failed upstream is a 503
// whose detail names no address: the upstream is an in-daemon listener, so the cause stays in the log.
func (s *Server) serveUpstream(w http.ResponseWriter, r *http.Request, m router.Match, op string) {
	target, err := url.Parse(m.Upstream)
	if err != nil || target.Scheme == "" || target.Host == "" {
		s.logger.WarnContext(r.Context(), "edge upstream is not a valid URL", "upstream", m.Upstream)
		fault.WriteProblem(w, fault.Unavailablef(op, "edge upstream is misconfigured"))
		return
	}
	if t, ok := observ.TargetFrom(r.Context()); ok {
		t.Namespace, t.Function = string(m.Namespace), m.Upstream
	}
	oidc.DropCookies(r) // funcd's sign-in cookies reach no backend (ADR-0335 Decision 8)
	// An upstream that trusts funcd as its proxy reads the caller's address from these headers, and funcd honors no
	// caller's own: the proxy then sets X-Forwarded-For to the client address (ADR-0354 Decision 4).
	for _, name := range [...]string{"X-Forwarded-For", "Forwarded", "X-Real-IP", "X-Forwarded-Host", "X-Forwarded-Proto"} {
		r.Header.Del(name)
	}
	asClient(r)
	// No edge PEP runs here, so the refusal says what an engine that is down says and names no hold (ADR-0290).
	if _, held := s.held.NamespaceMarker(m.Namespace); held {
		refuseHeld(w, fault.Unavailablef(op, "edge upstream unavailable"))
		return
	}
	remainder := stripMatched(r.URL.Path, m.StripPrefix)
	if m.KeepPath {
		kept, ok := pathx.Kept(r.URL.Path, m.Path, m.PrivatePaths)
		if !ok {
			fault.WriteProblem(w, fault.NotFoundf(op, "no route for %q", r.URL.Path))
			return
		}
		remainder = kept
	}
	if remainder == "" {
		remainder = "/"
	}
	logger := s.logger.With("upstream", m.Upstream)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = s.transport
	proxy.ErrorLog = slog.NewLogLogger(logger.Handler(), slog.LevelWarn)
	// An answer that breaks after it began reaches the caller begun: a Lake's proxy breaks one when its catalog save fails,
	// and an empty reply in its place makes a Quack client send the statement again, so it commits twice (#1385).
	proxy.FlushInterval = -1
	proxy.ErrorHandler = func(w http.ResponseWriter, pr *http.Request, perr error) {
		var tooLarge *http.MaxBytesError
		if errors.As(perr, &tooLarge) {
			fault.WriteProblem(w, fault.PayloadTooLargef(op, "request body exceeds %d bytes", tooLarge.Limit))
			return
		}
		logger.WarnContext(pr.Context(), "edge upstream call failed", "error", perr)
		fault.WriteProblem(w, fault.Unavailablef(op, "edge upstream unavailable"))
	}
	activator.KeepEdgeHeaders(proxy, w)
	// Address the upstream at its own root: replace the request path with the stripped remainder
	// (NewSingleHostReverseProxy's default Director would join the target path with the full request
	// path, keeping the matched prefix — we want it stripped).
	r.URL.Path = remainder
	r.URL.RawPath = ""
	proxy.ServeHTTP(w, r)
}

// authStance resolves the F77 auth stance for a request: the matched Route's mode if set, else the
// namespace's edgeDefaults.auth.mode, else `open` (the phased default), with the provider of an oidc one (ADR-0335).
// routeMode is "" for the path form or a Route with no auth set. It short-circuits without a store read when
// routeMode is set.
func (s *Server) authStance(r *http.Request, routeMode v1.AuthMode, routeOIDC *router.OIDCAuth, ns v1.NamespaceName) (v1.AuthMode, *router.OIDCAuth, error) {
	if routeMode != "" {
		return routeMode, routeOIDC, nil
	}
	spec, err := s.namespaceSpec(r, ns)
	if err != nil {
		return "", nil, err
	}
	if d := spec.EdgeDefaults; d != nil && d.Auth != nil && d.Auth.Mode != "" {
		return d.Auth.Mode, router.OIDCOf(d.Auth.RouteAuth()), nil
	}
	return v1.AuthOpen, nil, nil
}

// admitOIDC runs the edge's sign-in where the PEP runs (ADR-0335 Decision 2): before any wake or rate token. It
// reports whether the call goes on; without a sign-in configured it answers 503.
func (s *Server) admitOIDC(w http.ResponseWriter, r *http.Request, ns v1.NamespaceName, a *router.OIDCAuth) bool {
	if s.signIn == nil {
		fault.WriteProblem(w, fault.Unavailablef(callOp, "sign-in is unavailable"))
		return false
	}
	return s.signIn.Serve(w, r, ns, *a)
}

// exposureMode reads the target namespace's normalized exposure mode; an absent Namespace is implicit —
// so a Spec-less namespace still serves by name.
func (s *Server) exposureMode(r *http.Request, ns v1.NamespaceName) (v1.ExposureMode, error) {
	spec, err := s.namespaceSpec(r, ns)
	if err != nil {
		return "", err
	}
	return spec.DefaultExposure.Normalized(), nil
}

// namespaceSpec reads what a call's stance and exposure default to, with a context that cannot end: what comes before
// the PEP depends on the store alone. An absent Namespace is the zero spec, which is unset (ADR-0110 Decision 6.3,
// ADR-0113 Decision 3). Any other failed read refuses the call, as ADR-0176 Decision 2 rules for the edge aggregator;
// the refusal comes before the PEP, so its detail names neither the cause nor the namespace, which stay in the log.
func (s *Server) namespaceSpec(r *http.Request, ns v1.NamespaceName) (v1.NamespaceSpec, error) {
	obj, err := s.store.Get(context.WithoutCancel(r.Context()), v1.KindNamespace.GVK(), "", v1.ObjectName(ns))
	if fault.KindOf(err) == fault.NotFound {
		return v1.NamespaceSpec{}, nil
	}
	n, ok := obj.(*v1.Namespace)
	if err != nil || !ok {
		s.logger.WarnContext(r.Context(), "edge cannot read a namespace", "namespace", ns, "error", err)
		return v1.NamespaceSpec{}, fault.Unavailablef(callOp, "edge settings unavailable")
	}
	return n.Spec, nil
}

// stripMatched removes the matched route prefix to get the function-relative remainder,
// mirroring the gateway stripPrefix ("/orders" + "/orders/x" → "/x"; exact ⇒ prefix "" ⇒ "/").
func stripMatched(path, prefix string) string {
	if prefix == "" {
		return "/"
	}
	rest := strings.TrimPrefix(path, prefix)
	if rest == "" {
		return "/"
	}
	return rest
}

// parseFunctionPath splits "/function/<name>[/rest]" into the name and the remainder path
// (the shim's view, always starting "/"). ok=false if the path is not a function route.
func parseFunctionPath(path string) (name, rest string, ok bool) {
	if !strings.HasPrefix(path, pathPrefix) {
		return "", "", false
	}
	tail := strings.TrimPrefix(path, pathPrefix)
	if tail == "" {
		return "", "", false
	}
	name = tail
	rest = "/"
	if i := strings.IndexByte(tail, '/'); i >= 0 {
		name = tail[:i]
		rest = tail[i:]
	}
	if name == "" {
		return "", "", false
	}
	return name, rest, true
}
