// Package router is the edge request matcher (ADR-0110, F79): it compiles the Ready Route set
// into a host/path/method table and resolves a public data-plane request to a target
// (namespace, function). It RESOLVES, it does not proxy — the data-plane handler then runs the
// existing activator hop, so scale-to-zero is preserved. It is an internal component (interface
// + one table impl); no external driver is anticipated (the external gateway is the
// gateway.Gateway port's V2 concern, not this invoke-path matcher).
package router

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/platform/pathx"
)

// Router holds the compiled, replace-all Route table and resolves a request to a Match.
// Concurrency-safe.
type Router interface {
	// Program replaces the live table with the compiled Ready-route entries (mirrors the
	// gateway's replace-all ProgramRoutes). A host-less row answers on no reserved host nor on a name
	// under one (ADR-0240 Decision 4).
	Program(ctx context.Context, entries []Entry, reserved []string) error
	// Resolve returns the matched target for (host, path, method), or ok=false ⇒ the caller 404s
	// (no activator wake). The matched entry carries its namespace, so no namespace input is needed.
	Resolve(host, path, method string) (Match, bool)
	// Hosts returns the distinct non-empty hosts currently programmed (F74 reads this for SNI).
	Hosts() []string
}

// Entry is one Route's compiled contribution: its host + its rules + its auth stance (F77).
type Entry struct {
	Namespace v1.NamespaceName
	Host      string      // exact; "" matches any host but reserved ones (ADR-0240)
	Auth      v1.AuthMode // the Route's edge auth stance (ADR-0113); "" ⇒ inherit the namespace default
	Rules     []CompiledRule
	// Owner is the object the entry belongs to; required by the Aggregator, Owner.Namespace equal to Namespace.
	Owner Owner
	// Owned is a Route a Site or a Function controls (ADR-0241 Decision 6); a non-Route source is ruled as owned but
	// is never Disabled by its namespace's mode.
	Owned bool
	// Enabled is its Route's spec.enabled; nil is Decision 6's default.
	Enabled *bool
	// OIDC is the provider of an Auth oidc stance (ADR-0335); nil for another stance.
	OIDC *OIDCAuth
	// Refused, ProviderNotFound, ClientNotFound, ClientMismatch, ProviderConflict or ClientConflict, keeps the entry's
	// claims and makes each of its rows answer 503 (ADR-0335 Decision 10, ADR-0376 Decision 3); "" serves. The
	// aggregator sets the two conflicts itself.
	Refused string
}

// OIDCAuth is an oidc stance (ADR-0335 Decision 2): the OIDCProvider of the entry's namespace that signs callers in, the
// OIDCClient of that provider the host signs in with, "" for the provider's own (ADR-0376 Decision 3), and what a call
// that is not signed in gets.
type OIDCAuth struct {
	Provider        v1.ObjectName
	Client          v1.ObjectName
	Unauthenticated v1.Unauthenticated
}

// OIDCOf is a stance's OIDCAuth, nil unless its mode is oidc.
func OIDCOf(a *v1.RouteAuth) *OIDCAuth {
	provider, un, ok := a.OIDC()
	if !ok {
		return nil
	}
	return &OIDCAuth{Provider: provider, Client: a.Client, Unauthenticated: un}
}

// Getter reads one stored object, as store.Store does.
type Getter interface {
	Get(ctx context.Context, gvk v1.GroupVersionKind, ns v1.NamespaceName, name v1.ObjectName) (v1.Object, error)
}

// StanceRefusal is why the oidc stance a, at field of an object of namespace ns, cannot sign callers in, with a message:
// ProviderNotFound when its provider is missing (ADR-0335 Decision 10), else ClientNotFound when its client is missing
// and ClientMismatch when the client is another provider's (ADR-0376 Decision 3). It is "" for another stance and while
// both exist and agree; a failed read other than a NotFound is returned.
func StanceRefusal(ctx context.Context, st Getter, ns v1.NamespaceName, a *v1.RouteAuth, field string) (reason, message string, err error) {
	const op = "edge.router.StanceRefusal"
	provider, _, ok := a.OIDC()
	if !ok {
		return "", "", nil
	}
	_, err = st.Get(ctx, v1.KindOIDCProvider.GVK(), ns, provider)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		return ReasonProviderNotFound, fmt.Sprintf("%s.provider %q names no OIDCProvider of namespace %s", field, provider, ns), nil
	case err != nil:
		return "", "", fault.Wrapf(err, fault.KindOf(err), op, "get OIDCProvider %s/%s", ns, provider)
	case a.Client == "":
		return "", "", nil
	}
	obj, err := st.Get(ctx, v1.KindOIDCClient.GVK(), ns, a.Client)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		return ReasonClientNotFound, fmt.Sprintf("%s.client %q names no OIDCClient of namespace %s", field, a.Client, ns), nil
	case err != nil:
		return "", "", fault.Wrapf(err, fault.KindOf(err), op, "get OIDCClient %s/%s", ns, a.Client)
	}
	if c, ok := obj.(*v1.OIDCClient); ok && c.Spec.Provider != provider {
		return ReasonClientMismatch, fmt.Sprintf("%s.client %q is a client of the OIDCProvider %q, not of %q", field, a.Client,
			c.Spec.Provider, provider), nil
	}
	return "", "", nil
}

// CompiledRule is one path rule ready to match.
type CompiledRule struct {
	Path     string          // the rule prefix, e.g. "/orders"
	Exact    bool            // pathType == Exact
	Methods  map[string]bool // nil/empty ⇒ all methods
	Function v1.ObjectName
	// Auth is the rule's stance; "" uses Entry.Auth (ADR-0241 Decision 8).
	Auth v1.AuthMode
	// OIDC is the provider of an Auth oidc stance (ADR-0335); nil for another stance.
	OIDC *OIDCAuth
	// Static, when non-nil, is a static Bucket-prefix backend (ADR-0120, F82); Function is then unused
	// and the data-plane serves it via internal/edge/static (no activator hop).
	Static *v1.StaticBackend
	// Upstream, when non-empty, is a NODE-PRIVATE in-daemon reverse-proxy target (ADR-0138): the
	// data-plane reverse-proxies a match here instead of resolving a Function/Static. It is set ONLY
	// by trusted in-daemon reconcilers (the Lake reconciler → its lake::query PEP proxy),
	// never from a user-authored Route — a user backend has no Upstream arm, so the edge cannot be
	// pointed at an arbitrary in-daemon address (no SSRF). Function/Static are then unused.
	Upstream string
	// KeepPath forwards an Upstream match its cleaned request path whole, the rule's path kept: an add-on engine
	// serves under its own basePath (ADR-0332 Decision 5). PrivatePaths, under Path, are the edge's 404.
	KeepPath     bool
	PrivatePaths []string
}

// Match is the resolved target. StripPrefix is the matched rule's prefix the handler strips from
// the request path (empty for an Exact rule) to get the function-relative remainder.
type Match struct {
	Namespace   v1.NamespaceName
	Function    v1.ObjectName
	StripPrefix string
	// Path is the matched rule's path, as matched (ADR-0241 Decision 4 reads whether it lies under /function).
	Path string
	Auth v1.AuthMode // the matched rule's stance, else its Route's (ADR-0113, ADR-0241); "" ⇒ namespace default
	// Static is non-nil for a static backend (ADR-0120, F82): serve via internal/edge/static, no wake.
	Static *v1.StaticBackend
	// Upstream is non-empty for a node-private reverse-proxy backend (ADR-0138): the data-plane
	// reverse-proxies to it (no activator hop, no Function resolve). Trusted in-daemon target only.
	Upstream string
	// KeepPath and PrivatePaths are the matched rule's (ADR-0332 Decision 5).
	KeepPath     bool
	PrivatePaths []string
	// OIDC is the matched row's oidc stance (ADR-0335), nil for another stance.
	OIDC *OIDCAuth
	// Refused is the reason the row's entry answers 503 on its paths (ADR-0335 Decision 10); "" serves.
	Refused string
}

// compiled is one flattened matcher row (host + rule), sorted longest-path-first.
type compiled struct {
	host      string
	path      string
	exact     bool
	methods   map[string]bool
	namespace v1.NamespaceName
	function  v1.ObjectName
	static    *v1.StaticBackend
	upstream  string
	keepPath  bool
	private   []string
	auth      v1.AuthMode
	oidc      *OIDCAuth
	refused   string
}

// table is the in-process Router driver.
type table struct {
	mu       sync.RWMutex
	rows     []compiled
	reserved map[string]bool
}

// New returns an empty edge Router.
func New() Router { return &table{} }

func (t *table) Program(_ context.Context, entries []Entry, reserved []string) error {
	rows := make([]compiled, 0, len(entries))
	for _, e := range entries {
		for _, r := range e.Rules {
			auth, oidc := ruleStance(e, r)
			rows = append(rows, compiled{
				host:      e.Host,
				path:      matchedPath(r),
				exact:     r.Exact,
				methods:   r.Methods,
				namespace: e.Namespace,
				function:  r.Function,
				static:    r.Static,
				upstream:  r.Upstream,
				keepPath:  r.KeepPath,
				private:   r.PrivatePaths,
				auth:      auth,
				oidc:      oidc,
				refused:   e.Refused,
			})
		}
	}
	// Longest-path-first so a more specific prefix wins; a host-qualified row (non-empty host)
	// beats a wildcard-host row of equal path length (host is the tenant discriminator).
	sort.SliceStable(rows, func(i, j int) bool {
		if len(rows[i].path) != len(rows[j].path) {
			return len(rows[i].path) > len(rows[j].path)
		}
		return rows[i].host != "" && rows[j].host == ""
	})
	res := make(map[string]bool, len(reserved))
	for _, h := range reserved {
		res[canonicalHost(h)] = true
	}
	t.mu.Lock()
	t.rows, t.reserved = rows, res
	t.mu.Unlock()
	return nil
}

func (t *table) Resolve(host, path, method string) (Match, bool) {
	host = canonicalHost(host)
	t.mu.RLock()
	rows, reserved := t.rows, t.reserved
	t.mu.RUnlock()
	onReserved := onReservedHost(host, reserved)
	for i := range rows {
		row := &rows[i]
		if row.host == "" && onReserved || row.host != "" && row.host != host {
			continue
		}
		if len(row.methods) > 0 && !row.methods[method] {
			continue
		}
		if !matchPath(path, row.path, row.exact) {
			continue
		}
		strip := ""
		if !row.exact {
			strip = row.path
		}
		return Match{Namespace: row.namespace, Function: row.function, StripPrefix: strip, Path: row.path, Auth: row.auth,
			Static: row.static, Upstream: row.upstream, KeepPath: row.keepPath, PrivatePaths: row.private, OIDC: row.oidc,
			Refused: row.refused}, true
	}
	return Match{}, false
}

func (t *table) Hosts() []string {
	t.mu.RLock()
	rows := t.rows
	t.mu.RUnlock()
	seen := map[string]bool{}
	out := []string{}
	for i := range rows {
		if h := rows[i].host; h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	sort.Strings(out)
	return out
}

// ruleStance is a rule's stance, else its entry's (ADR-0241 Decision 8), with the provider of an oidc one.
func ruleStance(e Entry, r CompiledRule) (v1.AuthMode, *OIDCAuth) {
	auth, oidc := r.Auth, r.OIDC
	if auth == "" {
		auth, oidc = e.Auth, e.OIDC
	}
	if auth != v1.AuthOIDC {
		oidc = nil
	}
	return auth, oidc
}

// canonicalHost is the one spelling a host is claimed and matched by: lowercase, without a port, IPv6 brackets or
// a trailing dot. The Aggregator claims Entry hosts in it and Resolve matches the Host header in it, so a respelled
// host is the same claim (ADR-0110 Decision 3) and a Host header carrying a port still matches.
func canonicalHost(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(strings.ToLower(strings.Trim(h, "[]")), ".")
}

// matchPath is exact equality (Exact) or segment-aware prefix ("/x" matches "/x" and "/x/y",
// not "/x-2"), mirroring the gateway embedded matcher. The root prefix "/" is a catch-all: it roots
// a subtree, so it matches every path (a static site or a catch-all Route mounted at "/" — ADR-0120 §2;
// the naive prefix+"/" test would otherwise wrongly reduce "/" to matching only "/" itself).
func matchPath(path, prefix string, exact bool) bool {
	if exact {
		return path == prefix
	}
	if prefix == "/" {
		return true
	}
	return pathx.HasPrefix(path, prefix)
}

// matchedPath is the path a rule is matched, stripped and claimed by. A Prefix rule's trailing slash is not
// significant ("/api/" roots the same subtree as "/api", as in Gateway API), so it is dropped; "/" stays.
func matchedPath(r CompiledRule) string {
	if r.Exact {
		return r.Path
	}
	if p := strings.TrimRight(r.Path, "/"); p != "" {
		return p
	}
	return "/"
}
