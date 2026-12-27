package function

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	cedarauth "github.com/pyvvo/funcd/internal/auth/cedar"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/pooling"
	"github.com/pyvvo/funcd/internal/runtime"
	"github.com/pyvvo/funcd/internal/store"
)

// accessIndex is what a namespace grants its Functions outside their specs, built once per pass: per Function, the
// KV tables ("kv/<store>/<table>"), Bucket prefixes ("blob/<bucket>/<prefix>"), SQL databases ("sql/<database>") and
// Secrets ("secret/<name>", ADR-0327) it owns, and the grants it holds
// through RolesAssignments, EgressPolicies and Policies, each named by what it grants.
type accessIndex struct{ owned, grants map[v1.ObjectName][]string }

// pooled reports, with no I/O, whether fn runs in a pool worker: it declares a worker id and a pool host serves its
// runtime family (ADR-0050), and its runtime does not run from an image in a container, where every Function runs solo
// (ADR-0173 Decision 2, ADR-0359 Decision 1).
func (r *Reconciler) pooled(fn *v1.Function) bool {
	// A Function with a volume runs solo: no other Function may reach its volume, and a pool host mounts none (ADR-0262
	// Decision 9).
	return fn.Spec.Pooling.Worker != "" && r.poolHostFor(fn.Spec.Runtime) != nil && len(fn.Spec.Volumes) == 0 &&
		r.ownImage(fn.Spec.Runtime) == ""
}

// accessIn lists the namespace's KVStores, Buckets, SQLDatabases, Secrets, RolesAssignments, EgressPolicies and Policies once
// each into an accessIndex. An absent referent adds nothing; a List error fails the pass.
func (r *Reconciler) accessIn(ctx context.Context, ns v1.NamespaceName) (accessIndex, error) {
	const op = "function.accessIn"
	idx := accessIndex{owned: map[v1.ObjectName][]string{}, grants: map[v1.ObjectName][]string{}}
	list := func(k v1.Kind) ([]v1.Object, error) {
		res, err := r.store.List(ctx, k.GVK(), store.ListOptions{Namespace: ns})
		if err != nil {
			return nil, fault.Wrapf(err, fault.KindOf(err), op, "list %s", k)
		}
		return res.Items, nil
	}
	kvs, err := list(v1.KindKVStore)
	if err != nil {
		return accessIndex{}, err
	}
	for _, o := range kvs {
		if st, ok := o.(*v1.KVStore); ok {
			for _, t := range st.Spec.Tables {
				if t.Owner.Kind == v1.KindFunction { // a Job's table is no Function's, whatever its name (ADR-0351)
					idx.owned[t.Owner.Name] = append(idx.owned[t.Owner.Name], "kv/"+string(st.Name)+"/"+t.Name)
				}
			}
		}
	}
	buckets, err := list(v1.KindBucket)
	if err != nil {
		return accessIndex{}, err
	}
	for _, o := range buckets {
		if b, ok := o.(*v1.Bucket); ok {
			for _, p := range b.Spec.Prefixes {
				if p.Owner.Kind == v1.KindFunction { // a Lake's or a Job's prefix is no Function's, whatever its name (ADR-0275)
					idx.owned[p.Owner.Name] = append(idx.owned[p.Owner.Name], "blob/"+string(b.Name)+"/"+p.Name)
				}
			}
		}
	}
	dbs, err := list(v1.KindSQLDatabase)
	if err != nil {
		return accessIndex{}, err
	}
	for _, o := range dbs {
		if db, ok := o.(*v1.SQLDatabase); ok && db.Spec.Owner.Kind == v1.KindFunction {
			idx.owned[db.Spec.Owner.Name] = append(idx.owned[db.Spec.Owner.Name], "sql/"+string(db.Name))
		}
	}
	secrets, err := list(v1.KindSecret)
	if err != nil {
		return accessIndex{}, err
	}
	for _, o := range secrets {
		if sec, ok := o.(*v1.Secret); ok && sec.IsStore() && sec.Spec.Owner.Kind == v1.KindFunction {
			idx.owned[sec.Spec.Owner.Name] = append(idx.owned[sec.Spec.Owner.Name], "secret/"+string(sec.Name))
		}
	}
	ras, err := list(v1.KindRolesAssignment)
	if err != nil {
		return accessIndex{}, err
	}
	for _, o := range ras {
		if ra, ok := o.(*v1.RolesAssignment); ok {
			idx.addRolesAssignment(ra)
		}
	}
	eps, err := list(v1.KindEgressPolicy)
	if err != nil {
		return accessIndex{}, err
	}
	for _, o := range eps {
		if ep, ok := o.(*v1.EgressPolicy); ok {
			rules, merr := json.Marshal(ep.Spec.Rules)
			if merr != nil {
				return accessIndex{}, fault.Wrapf(merr, fault.Internal, op, "encode EgressPolicy %s", ep.Name)
			}
			grant := "egresspolicy/" + string(ep.Name) + "@" + sha256Hex(rules)
			for _, ref := range ep.Spec.AppliesTo {
				if ref.Kind == string(v1.KindFunction) { // a Job or an engine is in no pool (ADR-0351 Decision 3)
					idx.grants[ref.Name] = append(idx.grants[ref.Name], grant)
				}
			}
		}
	}
	// this namespace's Policies only: a Policy grants nothing outside its namespace, so another's must not split a pool
	pols, err := list(v1.KindPolicy)
	if err != nil {
		return accessIndex{}, err
	}
	for _, o := range pols {
		if p, ok := o.(*v1.Policy); ok {
			byFn, perr := cedarauth.FunctionGrants(p.Namespace, p.Name, p.Spec.Cedar)
			if perr != nil {
				return accessIndex{}, fault.Wrapf(perr, fault.KindOf(perr), op, "read Policy %s/%s", p.Namespace, p.Name)
			}
			for fn, gs := range byFn {
				idx.grants[fn] = append(idx.grants[fn], gs...)
			}
		}
	}
	return idx, nil
}

// addRolesAssignment adds a grant per entry whose principal is a Function: the role and scope it grants, both
// defaults applied, never the principal, so Functions granted one role on one scope stay together.
func (idx accessIndex) addRolesAssignment(ra *v1.RolesAssignment) {
	for _, e := range ra.Spec.Assignments {
		p := e.Principal
		if p == nil {
			p = ra.Spec.Principal
		}
		if p == nil || p.Kind != v1.PrincipalKindFunction {
			continue
		}
		scope := e.Scope
		if scope == nil {
			scope = ra.Spec.Scope
		}
		granted := struct {
			RoleRef v1.RoleRef   `json:"roleRef"`
			Scope   *v1.ScopeRef `json:"scope"`
		}{e.RoleRef, scope}
		data, err := json.Marshal(granted)
		if err != nil {
			continue // a struct of strings cannot fail to encode
		}
		idx.grants[p.Name] = append(idx.grants[p.Name], "rolesassignment/"+string(ra.Name)+"@"+sha256Hex(data))
	}
}

// sha256Hex is the hex SHA-256 of data.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// poolKeyFor returns fn's pool key IFF it is eligible to co-pool (pooled): its namespace, runtime, worker id and
// access — the KV tables and SQL databases it both owns and binds, every Bucket prefix it owns, its resource group and its grants
// from idx.
func (r *Reconciler) poolKeyFor(fn *v1.Function, idx accessIndex) (pooling.PoolKey, bool) {
	if !r.pooled(fn) {
		return pooling.PoolKey{}, false
	}
	var owned []string
	for _, o := range idx.owned[fn.Name] {
		if strings.HasPrefix(o, "blob/") || slices.ContainsFunc(fn.Spec.Bindings.KV, func(b v1.FunctionKV) bool {
			return o == "kv/"+string(b.Store)+"/"+b.Table
		}) || slices.ContainsFunc(fn.Spec.Bindings.SQL, func(b v1.FunctionSQL) bool { return o == "sql/"+string(b.Database) }) ||
			slices.ContainsFunc(fn.Spec.Bindings.Secret, func(s v1.ObjectName) bool { return o == "secret/"+string(s) }) {
			owned = append(owned, o)
		}
	}
	grants := slices.Clone(idx.grants[fn.Name])
	if rg := fn.ResourceGroup; rg != "" {
		grants = append(grants, "group/"+string(rg))
	}
	slices.Sort(grants)
	return pooling.KeyOf(fn, owned, slices.Compact(grants))
}

// AccessKinds are the kinds accessIn lists: a change to one can move a pooled Function to another pool, so the platform
// maps each kind's changes through MapAccess (ADR-0158 Decision 5; a Secret names its owner, ADR-0327 Decision 6).
func AccessKinds() []v1.Kind {
	return []v1.Kind{v1.KindKVStore, v1.KindBucket, v1.KindSQLDatabase, v1.KindSecret, v1.KindRolesAssignment, v1.KindEgressPolicy, v1.KindPolicy}
}

// MapAccess maps a change to one of AccessKinds to every Function of its namespace that declares a pool worker, Idle
// included: the change can move each to another pool.
func (r *Reconciler) MapAccess(ctx context.Context, obj v1.Object) []controller.Request {
	ns := obj.GetNamespace()
	res, err := r.store.List(ctx, v1.KindFunction.GVK(), store.ListOptions{Namespace: ns})
	if err != nil {
		r.logger.Warn("could not list the Functions an access change affects", "namespace", ns, "err", err)
		return nil
	}
	var out []controller.Request
	for _, o := range res.Items {
		if fn, ok := o.(*v1.Function); ok && fn.Spec.Pooling.Worker != "" {
			out = append(out, controller.Request{GVK: v1.KindFunction.GVK(), Namespace: fn.Namespace, Name: fn.Name})
		}
	}
	return out
}

// MapPoolDisplaced maps a pooled Function whose spec no pass has seen yet (a create, or a change that can move it into
// a pool key) to the asleep members of its key it pushes past the first PoolLimit names and that do not show PoolFull
// yet. An asleep member's pass sets no requeue, so without this event it would learn it is displaced only at a call
// (ADR-0193 Decision 4).
func (r *Reconciler) MapPoolDisplaced(ctx context.Context, obj v1.Object) []controller.Request {
	fn, ok := obj.(*v1.Function)
	if !ok || fn.Spec.Pooling.Worker == "" || fn.Status.ObservedGeneration >= fn.Generation {
		return nil
	}
	idx, err := r.accessIn(ctx, fn.Namespace)
	if err != nil {
		r.logger.Warn("could not read the access a new pool member is keyed by", "namespace", fn.Namespace, "err", err)
		return nil
	}
	key, ok := r.poolKeyFor(fn, idx)
	if !ok {
		return nil
	}
	all, err := r.rankedMembers(ctx, key, idx)
	if err != nil {
		r.logger.Warn("could not list the members a new pool member can displace", "namespace", fn.Namespace, "err", err)
		return nil
	}
	var out []controller.Request
	for _, m := range all[min(len(all), r.poolLimit):] {
		if c, held := m.Status.Conditions.Get(condPoolFull); r.asleep(m) && (!held || c.Status != v1.ConditionTrue) {
			out = append(out, controller.Request{GVK: v1.KindFunction.GVK(), Namespace: m.Namespace, Name: m.Name})
		}
	}
	return out
}

// poolSetKey names a pool worker's member set.
func poolSetKey(ns v1.NamespaceName, worker v1.ObjectName) string {
	return string(ns) + "/" + string(worker)
}

// setPoolMembers records the member set of a pool worker before it is created, so its first records are kept.
func (r *Reconciler) setPoolMembers(ns v1.NamespaceName, worker v1.ObjectName, members []v1.ObjectName) {
	r.poolMu.Lock()
	defer r.poolMu.Unlock()
	r.poolSets[poolSetKey(ns, worker)] = slices.Clone(members)
}

// PoolMembers is a snapshot of the member set last recorded for pool worker `worker` in ns: its names and a lookup
// over them. ok is false when none is recorded.
func (r *Reconciler) PoolMembers(ns v1.NamespaceName, worker v1.ObjectName) (members []v1.ObjectName, isMember func(name string) bool, ok bool) {
	r.poolMu.Lock()
	set, ok := r.poolSets[poolSetKey(ns, worker)]
	r.poolMu.Unlock()
	if !ok {
		return nil, func(string) bool { return false }, false
	}
	members = slices.Clone(set)
	byName := make(map[string]bool, len(members))
	for _, m := range members {
		byName[string(m)] = true
	}
	return members, func(name string) bool { return byName[name] }, true
}

// poolDrain is a key's pool-rebuild switch record (ADR-0190 Decision 8, ADR-0224 Decisions 2-5). Guarded by poolMu.
type poolDrain struct {
	next        runtime.InstanceID // the worker of the current manifest
	since       time.Time          // when next was first seen listening; zero before: the load clock
	nextCreated time.Time          // next's CreatedAt; a newer one (restartPool, same ID) resets since
	from        runtime.InstanceID // the worker carried members are handed until the switch
	switched    time.Time          // when the resolver moved to next; zero while it waits: the drain clock
	carried     []v1.ObjectName    // the members handed from until the switch
}
