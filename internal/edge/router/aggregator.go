package router

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"sort"
	"sync"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
)

// Programmer is the replace-all sink the Aggregator drives — the edge Router's Program. Router
// satisfies it; the aggregator depends only on this narrow method.
type Programmer interface {
	Program(ctx context.Context, entries []Entry, reserved []string) error
}

// Owner names the object an Entry belongs to (ADR-0176): claims are arbitrated and verdicts reported per owner.
type Owner struct {
	Kind      v1.Kind
	Namespace v1.NamespaceName
	Name      v1.ObjectName
}

// Verdict is the aggregator's ruling on one Entry: Reason "" means the entry is programmed (ADR-0176).
type Verdict struct {
	Owner   Owner
	Reason  string
	Message string
	// Host is the host the entry claims, in canonicalHost's spelling; "" is any host but reserved ones (ADR-0240).
	Host string
}

// NamespaceDefaults is what the aggregator reads of an entry's Namespace: its exposure mode (ADR-0241 Decision 2), and
// the provider of an oidc edgeDefaults.auth, which its entries inherit (ADR-0335 Decision 3); nil for another stance.
type NamespaceDefaults struct {
	Mode v1.ExposureMode
	OIDC *OIDCAuth
}

// DefaultsFunc reads a namespace's defaults; a NotFound error means implicit, with no stance.
type DefaultsFunc func(ctx context.Context, ns v1.NamespaceName) (NamespaceDefaults, error)

// NotifyFunc asks the owner's reconciler to run again. It must not block: the aggregator calls it after
// releasing its lock, once per owner whose verdict another source's Set changed.
type NotifyFunc func(Owner)

// EntrySetter contributes ONE named source's edge entries to a shared edge table (ADR-0138). Set replaces this
// source's slice (nil/empty clears it); the implementation arbitrates the claims of every source and programs the
// winners exactly once (ADR-0176). A validation or DefaultsFunc error returns (nil, err) with nothing committed. A
// Program error returns (nil, err) with the source map committed, so the next Set re-programs it.
type EntrySetter interface {
	Set(ctx context.Context, source string, entries []Entry) ([]Verdict, error)
}

// The verdict reasons the aggregator gives (ADR-0110 Decision 3, ADR-0176).
const (
	reasonReservedPath  = "ReservedPath"
	reasonHostRequired  = "HostRequired"
	reasonRouteConflict = "RouteConflict"
	reasonEdgeStarting  = "EdgeStarting"
	reasonHostReserved  = "HostReserved"
	reasonDisabled      = "Disabled"
)

// ReasonProviderConflict refuses an entry that names another OIDCProvider than an earlier entry of its host; it
// keeps its claims and answers 503 (ADR-0335 Decisions 3 and 10).
const ReasonProviderConflict = "ProviderConflict"

// ReasonProviderNotFound is an entry whose oidc stance names no OIDCProvider of its namespace; it keeps its claims and
// answers 503 (ADR-0335 Decision 10).
const ReasonProviderNotFound = "ProviderNotFound"

// The reasons of an entry whose oidc stance's client cannot sign callers in, each keeping the entry's claims, which
// answer 503 (ADR-0376 Decision 3): ClientNotFound names no OIDCClient of the namespace, ClientMismatch names one of
// another provider, and ClientConflict, which the aggregator sets after ProviderConflict, uses another client than an
// earlier entry of its host, unset included, or two itself.
const (
	ReasonClientNotFound = "ClientNotFound"
	ReasonClientMismatch = "ClientMismatch"
	ReasonClientConflict = "ClientConflict"
)

// routeSource is the Route reconciler's source key: until it has Set once, no entry of a later kind rank is
// programmed (ADR-0176 Decision 6).
const routeSource = "routes"

// functionPath is the by-name invoke form the data plane serves after the edge table (dataplane.pathPrefix).
const functionPath = "/function"

// kindRank orders the sources' kinds on an exact (namespace, name) tie (ADR-0176 Decision 2); a kind without a
// rank is refused.
func kindRank(k v1.Kind) (int, bool) {
	switch k {
	case v1.KindRoute:
		return 0, true
	case v1.KindLake:
		return 1, true
	case v1.KindAddonObject: // ranked after the Lake (ADR-0332 Decision 5)
		return 2, true
	default:
		return 0, false
	}
}

// Aggregator is the sole writer of a Router's replace-all edge table and the one arbiter of its claims
// (ADR-0138, ADR-0176): it stores each source's entries, rules on every entry, and programs the winners. Safe for
// concurrent use.
type Aggregator struct {
	p        Programmer
	defaults DefaultsFunc
	notify   NotifyFunc
	base     string
	log      *slog.Logger

	mu        sync.Mutex
	sources   map[string][]Entry
	routesSet bool
	verdicts  map[Owner]Verdict // as last programmed
}

// NewAggregator builds an Aggregator over the edge Router's replace-all Program. A nil defaults treats every
// namespace as implicit, with no stance; a nil notify notifies no one; a baseDomain of "" means "localhost" (ADR-0240); a nil
// log is slog.Default.
func NewAggregator(p Programmer, defaults DefaultsFunc, notify NotifyFunc, baseDomain string, log *slog.Logger) *Aggregator {
	if log == nil {
		log = slog.Default()
	}
	return &Aggregator{
		p:        p,
		defaults: defaults,
		notify:   notify,
		base:     baseDomain,
		log:      log.With("component", "edge.router.aggregator"),
		sources:  make(map[string][]Entry),
		verdicts: make(map[Owner]Verdict),
	}
}

// Set replaces source's entries, arbitrates every stored entry, and programs the winners in one Router.Program
// call under the lock. It returns the verdicts of source's entries in their order, then notifies every owner of
// another source whose verdict changed.
func (a *Aggregator) Set(ctx context.Context, source string, entries []Entry) ([]Verdict, error) {
	const op = "edge.router.aggregator.Set"
	if source == "" {
		return nil, fault.Invalidf(op, "route source key must not be empty")
	}
	stored := make([]Entry, len(entries))
	for i, e := range entries {
		if err := validOwner(e); err != nil {
			return nil, fault.Invalidf(op, "source %q entry %d: %s", source, i, err)
		}
		// ADR-0240 Decision 3: a host-less entry of a non-default namespace claims its namespace host.
		if e.Host = canonicalHost(e.Host); e.Host == "" {
			e.Host = NamespaceHost(e.Namespace, a.base)
		}
		stored[i] = e
	}

	a.mu.Lock()
	sources := maps.Clone(a.sources)
	if len(entries) == 0 {
		delete(sources, source)
	} else {
		sources[source] = stored
	}
	routesSet := a.routesSet || source == routeSource
	slots, verdicts, programmed, reserved, err := a.arbitrate(ctx, sources, routesSet)
	if err != nil {
		a.mu.Unlock()
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "read namespace exposure mode (source %q)", source)
	}
	a.sources, a.routesSet = sources, routesSet
	if err := a.p.Program(ctx, programmed, reserved); err != nil {
		a.mu.Unlock()
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "program aggregated edge table (%d entries, source %q)", len(programmed), source)
	}
	next := make(map[Owner]Verdict, len(verdicts))
	var mine []Verdict
	var changed []Owner
	for i, v := range verdicts {
		next[v.Owner] = v
		if slots[i].source == source {
			mine = append(mine, v)
		} else if prev, ok := a.verdicts[v.Owner]; !ok || prev != v {
			changed = append(changed, v.Owner)
		}
	}
	a.verdicts = next
	a.mu.Unlock()

	if a.notify != nil {
		for _, o := range changed {
			a.notify(o)
		}
	}
	return mine, nil
}

func validOwner(e Entry) error {
	switch {
	case e.Owner.Name == "" || e.Owner.Kind == "":
		return fmt.Errorf("owner must name a kind and an object")
	case e.Owner.Namespace != e.Namespace:
		return fmt.Errorf("owner namespace %q differs from entry namespace %q", e.Owner.Namespace, e.Namespace)
	}
	if _, ok := kindRank(e.Owner.Kind); !ok {
		return fmt.Errorf("kind %q has no edge rank", e.Owner.Kind)
	}
	return nil
}

// slot is one stored entry and the source it came from.
type slot struct {
	source string
	entry  Entry
	rank   int
}

// heldClaim is a programmed rule's claim on a (host, path): nil methods claim every method.
type heldClaim struct {
	methods map[string]bool
	owner   Owner
}

// arbitrate rules on every entry of sources in (namespace, owned, name, kind rank) order, every entry that is not
// owned first within a namespace (ADR-0241 Decision 7): Disabled, else ReservedPath, else HostRequired, else
// HostReserved, else EdgeStarting, else RouteConflict, else ProviderConflict, else ClientConflict, either programmed
// refused with its claims, else programmed (ADR-0240 Decision 5, ADR-0241 Decision 6, ADR-0335 Decision 3, ADR-0376
// Decision 3).
// It returns the slots in source-key order, each slot's verdict, the programmed entries in ruling order and the
// reserved namespace hosts. The caller must hold a.mu.
func (a *Aggregator) arbitrate(ctx context.Context, sources map[string][]Entry, routesSet bool) ([]slot, []Verdict, []Entry, []string, error) {
	keys := make([]string, 0, len(sources))
	for k := range sources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var slots []slot
	for _, k := range keys {
		for _, e := range sources[k] {
			rank, _ := kindRank(e.Owner.Kind)
			slots = append(slots, slot{source: k, entry: e, rank: rank})
		}
	}
	order := make([]int, len(slots))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		x, y := slots[order[i]], slots[order[j]]
		if x.entry.Owner.Namespace != y.entry.Owner.Namespace {
			return x.entry.Owner.Namespace < y.entry.Owner.Namespace
		}
		if ox, oy := ruledAsOwned(x.entry), ruledAsOwned(y.entry); ox != oy {
			return oy
		}
		if x.entry.Owner.Name != y.entry.Owner.Name {
			return x.entry.Owner.Name < y.entry.Owner.Name
		}
		return x.rank < y.rank
	})

	reserving := a.reserving(slots)
	defaults := map[v1.NamespaceName]NamespaceDefaults{}
	held := map[string][]heldClaim{}
	providers := map[string]hostProvider{}
	verdicts := make([]Verdict, len(slots))
	programmed := make([]Entry, 0, len(slots))
	for _, i := range order {
		s := &slots[i]
		v := Verdict{Owner: s.entry.Owner, Host: s.entry.Host}
		nd, err := a.defaultsOf(ctx, defaults, s.entry.Namespace)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		mode := nd.Mode
		switch p, reserved := reservedPath(s.entry); {
		case disabled(s.entry, mode):
			v.Reason, v.Message = reasonDisabled, "the entry is disabled"
		case reserved:
			v.Reason, v.Message = reasonReservedPath, fmt.Sprintf("path %q is reserved for claims without a host", p)
		default:
			msg, hostReserved := a.hostReserved(reserving, s.entry)
			switch winner, conflict := firstConflict(held, s.entry); {
			case s.entry.Host == "" && mode == v1.ExposureExplicit:
				v.Reason, v.Message = reasonHostRequired, "an explicit-mode namespace requires a host"
			case hostReserved:
				v.Reason, v.Message = reasonHostReserved, msg
			case s.rank > 0 && !routesSet:
				v.Reason, v.Message = reasonEdgeStarting, "held until the Route table loads"
			case conflict:
				v.Reason = reasonRouteConflict
				v.Message = fmt.Sprintf("conflicts with %s %s/%s on (host, path, method)", winner.Kind, winner.Namespace, winner.Name)
			default:
				e := s.entry
				if reason, msg := providerConflict(providers, e, nd.OIDC); reason != "" {
					v.Reason, v.Message = reason, msg
					e.Refused = reason
				}
				hold(held, e)
				programmed = append(programmed, e)
			}
		}
		verdicts[i] = v
	}
	reserved := make([]string, 0, len(reserving))
	for ns := range reserving {
		reserved = append(reserved, NamespaceHost(ns, a.base))
	}
	sort.Strings(reserved)
	return slots, verdicts, programmed, reserved, nil
}

// reserving returns the namespaces that reserve their namespace host: those with a stored entry on it or on a
// name under it (ADR-0240 Decision 4).
func (a *Aggregator) reserving(slots []slot) map[v1.NamespaceName]bool {
	out := map[v1.NamespaceName]bool{}
	for i := range slots {
		e := &slots[i].entry
		if ns := NamespaceOfHost(e.Host, a.base); ns != "" && ns == e.Namespace {
			out[ns] = true
		}
	}
	return out
}

// hostReserved reports why e may not claim its host: the host names another namespace that reserves it, or e has a
// rule under /function on a host that names another namespace (ADR-0240 Decisions 4 and 6).
func (a *Aggregator) hostReserved(reserving map[v1.NamespaceName]bool, e Entry) (string, bool) {
	ns := NamespaceOfHost(e.Host, a.base)
	if ns == "" || ns == e.Namespace {
		return "", false
	}
	for _, r := range e.Rules {
		if IsFunctionPath(r.Path) {
			return fmt.Sprintf("path %q on host %q belongs to namespace %q", r.Path, e.Host, ns), true
		}
	}
	if reserving[ns] {
		return fmt.Sprintf("host %q is reserved for namespace %q", e.Host, ns), true
	}
	return "", false
}

// ruledAsOwned is an owned Route or a non-Route source: both are ruled after a namespace's other Routes.
func ruledAsOwned(e Entry) bool { return e.Owned || e.Owner.Kind != v1.KindRoute }

// disabled is an entry turned off by its Route's spec.enabled, or an owned Route with enabled unset in an explicit
// namespace (ADR-0241 Decision 6). A non-Route source is never Disabled by the mode.
func disabled(e Entry, mode v1.ExposureMode) bool {
	return RouteDisabled(e.Enabled, e.Owned && e.Owner.Kind == v1.KindRoute, mode)
}

// RouteDisabled reports whether a Route is off: its spec.enabled is false, or, owned by a workload, it leaves enabled
// unset in an explicit namespace (ADR-0241 Decision 6).
func RouteDisabled(enabled *bool, owned bool, mode v1.ExposureMode) bool {
	if enabled != nil {
		return !*enabled
	}
	return owned && mode == v1.ExposureExplicit
}

// defaultsOf returns a namespace's defaults, reading each namespace at most once per arbitration.
func (a *Aggregator) defaultsOf(ctx context.Context, read map[v1.NamespaceName]NamespaceDefaults, ns v1.NamespaceName) (NamespaceDefaults, error) {
	if a.defaults == nil {
		return NamespaceDefaults{Mode: v1.ExposureImplicit}, nil
	}
	if d, ok := read[ns]; ok {
		return d, nil
	}
	d, err := a.defaults(ctx, ns)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		d = NamespaceDefaults{Mode: v1.ExposureImplicit}
	case err != nil:
		return NamespaceDefaults{}, err
	}
	d.Mode = d.Mode.Normalized()
	read[ns] = d
	return d, nil
}

// reservedPath reports the first rule of a host-less entry that would shadow the by-name /function/<name> form,
// or a host-less Lake rule at "/" (ADR-0176 Decision 5). The cleaned path is checked.
func reservedPath(e Entry) (string, bool) {
	if e.Host != "" {
		return "", false
	}
	for _, r := range e.Rules {
		if IsFunctionPath(r.Path) {
			return r.Path, true
		}
		if path.Clean(r.Path) == "/" && e.Owner.Kind == v1.KindLake {
			return r.Path, true
		}
	}
	return "", false
}

// hostProvider is the OIDCProvider and the OIDCClient, "" for the provider's own, that a host's first entry naming a
// provider uses (ADR-0335 Decision 3, ADR-0376 Decision 3), and that entry.
type hostProvider struct {
	namespace v1.NamespaceName
	name      v1.ObjectName
	client    v1.ObjectName
	owner     Owner
}

// providerConflict reports why e is refused: ProviderConflict when it uses another OIDCProvider than an earlier entry of
// its host, or two itself, else ClientConflict when it uses another client of that provider, the provider's own
// included, or two itself; else it records what e uses and returns "". A rule that sets no stance, on an entry that
// sets none, uses inherited, its namespace's, unless it is an upstream row, which the namespace's stance never reaches
// (ADR-0335 Decisions 2 and 3). An entry already refused uses none.
func providerConflict(providers map[string]hostProvider, e Entry, inherited *OIDCAuth) (reason, message string) {
	if e.Refused != "" {
		return "", ""
	}
	var uses []hostProvider
	for _, r := range e.Rules {
		auth, oidc := ruleStance(e, r)
		if auth == "" && r.Upstream == "" && inherited != nil {
			auth, oidc = v1.AuthOIDC, inherited
		}
		if auth == v1.AuthOIDC && oidc != nil {
			uses = append(uses, hostProvider{namespace: e.Namespace, name: oidc.Provider, client: oidc.Client, owner: e.Owner})
		}
	}
	first, held := providers[e.Host]
	for i, p := range uses {
		if held && (first.namespace != p.namespace || first.name != p.name) {
			return ReasonProviderConflict, fmt.Sprintf("uses OIDCProvider %s/%s on host %q, where %s %s/%s uses %s/%s", p.namespace,
				p.name, e.Host, first.owner.Kind, first.owner.Namespace, first.owner.Name, first.namespace, first.name)
		}
		if i > 0 && uses[i-1].name != p.name {
			return ReasonProviderConflict, fmt.Sprintf("uses two OIDCProviders on host %q, %s and %s", e.Host, uses[i-1].name, p.name)
		}
	}
	for i, p := range uses {
		if held && first.client != p.client {
			return ReasonClientConflict, fmt.Sprintf("uses %s on host %q, where %s %s/%s uses %s", clientOf(p), e.Host,
				first.owner.Kind, first.owner.Namespace, first.owner.Name, clientOf(first))
		}
		if i > 0 && uses[i-1].client != p.client {
			return ReasonClientConflict, fmt.Sprintf("uses two clients on host %q, %s and %s", e.Host, clientOf(uses[i-1]), clientOf(p))
		}
	}
	if len(uses) > 0 && !held {
		providers[e.Host] = uses[0]
	}
	return "", ""
}

// clientOf names the client p uses, for a message.
func clientOf(p hostProvider) string {
	if p.client == "" {
		return fmt.Sprintf("the own client of OIDCProvider %s/%s", p.namespace, p.name)
	}
	return fmt.Sprintf("OIDCClient %s/%s", p.namespace, p.client)
}

func claimKey(host, path string) string { return host + "\x00" + path }

// firstConflict returns the owner of the first held claim one of e's rules intersects: same host and path, and
// method sets that intersect (an empty set is every method). An owner never conflicts with itself.
func firstConflict(held map[string][]heldClaim, e Entry) (Owner, bool) {
	for _, r := range e.Rules {
		for _, h := range held[claimKey(e.Host, matchedPath(r))] {
			if h.owner != e.Owner && methodsIntersect(h.methods, r.Methods) {
				return h.owner, true
			}
		}
	}
	return Owner{}, false
}

func hold(held map[string][]heldClaim, e Entry) {
	for _, r := range e.Rules {
		k := claimKey(e.Host, matchedPath(r))
		held[k] = append(held[k], heldClaim{methods: r.Methods, owner: e.Owner})
	}
}

func methodsIntersect(a, b map[string]bool) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	for m, ok := range a {
		if ok && b[m] {
			return true
		}
	}
	return false
}
