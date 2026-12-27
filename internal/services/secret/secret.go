// Package secret is the function-facing secret service (ADR-0249): it answers the local API's /secret routes with the
// keys and values of the Secrets a workload binds, on every read and with no cache, each Secret asked secret::read as
// the calling workload (ADR-0321), and the readiness check's question for each of them. A call that names no Secret
// reads the config Secrets; one that names a Secret reads that one. Only a Store takes a write, of its writers, asked
// secret::write as the calling workload (ADR-0327, ADR-0379). The package also keeps the Stores' entries in the KV
// engine, sealed, and their objects' status.
package secret

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/auth"
	"github.com/pyvvo/funcd/internal/kvstore"
	"github.com/pyvvo/funcd/internal/quota"
	"github.com/pyvvo/funcd/internal/secrets"
	"github.com/pyvvo/funcd/internal/services"
	kvsvc "github.com/pyvvo/funcd/internal/services/kv"
	"github.com/pyvvo/funcd/internal/store"
)

// Resolver resolves Secret names into one key-value map for id (ADR-0057); *secrets.Resolver satisfies it.
type Resolver interface {
	ResolveEnv(ctx context.Context, id auth.Identity, ns v1.NamespaceName, names []string) (map[string]string, error)
	CheckRead(ctx context.Context, id auth.Identity, ns v1.NamespaceName, name string) error
	CheckWrite(ctx context.Context, id auth.Identity, ns v1.NamespaceName, name string) error
}

// Deps carries what the Facade needs. Quota nil is quota.None.
type Deps struct {
	Store    store.Store
	Resolver Resolver
	Entries  Entries
	KV       kvstore.KV // what Entries keeps its records in, whose sizes a Store's quota counts
	Quota    quota.Checker
}

// Facade implements local.Secrets.
type Facade struct {
	store    store.Store
	resolver Resolver
	entries  Entries
	kv       kvstore.KV
	quota    quota.Checker
}

// NewFacade builds the Facade.
func NewFacade(d Deps) (*Facade, error) {
	const op = "secret.NewFacade"
	if d.Store == nil || d.Resolver == nil || d.Entries == nil || d.KV == nil {
		return nil, fault.Invalidf(op, "a store, a resolver, the Stores' entries and their KV engine are required")
	}
	chk := d.Quota
	if chk == nil {
		chk = quota.None
	}
	return &Facade{store: d.Store, resolver: d.Resolver, entries: d.Entries, kv: d.KV, quota: chk}, nil
}

// List returns the sorted keys of the config Secrets fn binds, an empty list when none (never nil, so the route answers
// {"keys": []}).
func (f *Facade) List(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef) ([]string, error) {
	values, err := f.values(ctx, ns, fn)
	if err != nil {
		return nil, err
	}
	return append([]string{}, slices.Sorted(maps.Keys(values))...), nil
}

// Get returns key's value among the config Secrets fn binds, or found false when none holds it.
func (f *Facade) Get(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, key string) (string, bool, error) {
	values, err := f.values(ctx, ns, fn)
	if err != nil {
		return "", false, err
	}
	v, ok := values[key]
	return v, ok, nil
}

// values resolves the config Secrets fn's current spec binds (ADR-0249 Decision 2); each bound Secret, a Store too, is
// asked secret::read as fn (ADR-0321 Decision 3), so a forbid on one fails the whole read. A later Secret's key wins and
// FUNCD_ keys are dropped, as in a worker's env (ADR-0092).
func (f *Facade) values(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef) (map[string]string, error) {
	const op = "secret.values"
	bindings, err := f.bindings(ctx, ns, fn)
	if err != nil {
		return nil, err
	}
	names := bindings.Secret
	out := map[string]string{}
	if len(names) == 0 {
		return out, nil
	}
	resolved, err := f.resolver.ResolveEnv(ctx, secrets.WorkloadIdentity(fn.Kind, ns, fn.Name), ns, objectNames(names))
	if fault.KindOf(err) == fault.NotFound {
		return nil, secrets.ErrSecretMissing.Wrapf(err, op, "resolve the Secrets of %s", fn)
	}
	if err != nil {
		return nil, err
	}
	secrets.MergeEnvGuarded(out, resolved, nil)
	return out, nil
}

// bound is Secret binding of ns, which fn must bind (ADR-0327 Decision 4).
func (f *Facade) bound(ctx context.Context, op string, ns v1.NamespaceName, fn v1.WorkloadRef, binding string) (*v1.Secret, error) {
	bindings, err := f.bindings(ctx, ns, fn)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(bindings.Secret, v1.ObjectName(binding)) {
		return nil, secrets.ErrNoBinding.Errorf(op, "%s in %q does not bind Secret %q", fn, ns, binding)
	}
	sec, err := f.secret(ctx, op, ns, binding)
	if fault.KindOf(err) == fault.NotFound {
		return nil, secrets.ErrSecretMissing.Wrapf(err, op, "get secret %q", binding)
	}
	return sec, err
}

func (f *Facade) secret(ctx context.Context, op string, ns v1.NamespaceName, name string) (*v1.Secret, error) {
	obj, err := f.store.Get(ctx, v1.KindSecret.GVK(), ns, v1.ObjectName(name))
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "get secret %q", name)
	}
	sec, ok := obj.(*v1.Secret)
	if !ok {
		return nil, fault.Internalf(op, "object %s/%s is not a Secret", ns, name)
	}
	return sec, nil
}

// readable is bound, asked secret::read as fn.
func (f *Facade) readable(ctx context.Context, op string, ns v1.NamespaceName, fn v1.WorkloadRef, binding string) (*v1.Secret, error) {
	sec, err := f.bound(ctx, op, ns, fn, binding)
	if err != nil {
		return nil, err
	}
	return sec, f.resolver.CheckRead(ctx, secrets.WorkloadIdentity(fn.Kind, ns, fn.Name), ns, binding)
}

// GetFrom returns key's value in Secret binding, or found false when that Secret holds no such key: a Store's entry, or
// a config Secret's data but for a FUNCD_ key, which no reader gets (ADR-0379 Decision 6).
func (f *Facade) GetFrom(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, binding, key string) (string, bool, error) {
	const op = "secret.GetFrom"
	sec, err := f.readable(ctx, op, ns, fn, binding)
	if err != nil {
		return "", false, err
	}
	if sec.IsStore() {
		if err := kvsvc.CheckKeyLimit(op, key); err != nil {
			return "", false, err
		}
		v, found, err := f.entries.Get(ctx, ns, sec.Name, key)
		return string(v), found, err
	}
	v, found := sec.Spec.Data[key]
	if !found || secrets.IsReservedKey(key) {
		return "", false, nil
	}
	if p := secrets.EnvValueProblem(string(v)); p != "" {
		return "", false, secrets.ErrValueNotText.Errorf(op, "secret %q key %q %s", binding, key, p)
	}
	return string(v), true, nil
}

// ListFrom returns the sorted keys of Secret binding that start with prefix, as GetFrom reads them; never nil.
func (f *Facade) ListFrom(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, binding, prefix string) ([]string, error) {
	sec, err := f.readable(ctx, "secret.ListFrom", ns, fn, binding)
	if err != nil {
		return nil, err
	}
	if sec.IsStore() {
		return f.entries.List(ctx, ns, sec.Name, prefix)
	}
	out := []string{}
	for _, k := range slices.Sorted(maps.Keys(sec.Spec.Data)) {
		if strings.HasPrefix(k, prefix) && !secrets.IsReservedKey(k) {
			out = append(out, k)
		}
	}
	return out, nil
}

// CheckRead answers the readiness check for Secret name, which fn binds: may fn read it (ADR-0321 Decision 4), and is it
// Ready when it is a Store, as a bound SQLDatabase must be (ADR-0379 Decision 11). A missing Secret passes: the start
// check answers for it.
func (f *Facade) CheckRead(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, name string) error {
	const op = "secret.CheckRead"
	if err := f.resolver.CheckRead(ctx, secrets.WorkloadIdentity(fn.Kind, ns, fn.Name), ns, name); err != nil {
		return err
	}
	sec, err := f.secret(ctx, op, ns, name)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		return nil
	case err != nil:
		return err
	case !sec.IsStore():
		return nil
	}
	ready, _ := sec.Status.Conditions.Get(condReady)
	if ready.Status != v1.ConditionTrue {
		return secrets.ErrStoreNotReady.Errorf(op, "Store %q is not Ready: %s", name, cmp.Or(ready.Message, "funcd has not checked it yet"))
	}
	return nil
}

// Put sets key of Store binding, which fn binds and may write, to value: one write of the KV engine, under the Store's
// caps and its quota (ADR-0379 Decision 3).
func (f *Facade) Put(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, binding, key, value string) error {
	const op = "secret.Put"
	sec, err := f.writable(ctx, op, ns, fn, binding)
	if err != nil {
		return err
	}
	if p := secrets.EnvValueProblem(value); p != "" {
		return secrets.ErrValueNotText.Errorf(op, "secret %q key %q %s", binding, key, p)
	}
	q := sec.Spec.Quota
	if err := kvsvc.CheckCaps(op, key, len(value), q.EffectiveMaxKeyBytes(), q.EffectiveMaxValueBytes()); err != nil {
		return err
	}
	settle, err := kvsvc.AdmitPut(ctx, f.quota, f.kv, quota.Subject{Kind: v1.KindSecret, Namespace: ns, Name: sec.Name},
		Stores.Prefix(ns, sec.Name)+key, len(value)+sealedOverhead)
	if err != nil {
		return err
	}
	err = f.entries.Put(ctx, ns, sec.Name, key, []byte(value))
	settle(err == nil)
	return err
}

// Delete removes key from Store binding, which fn binds and may write; a key the Store lacks is no error.
func (f *Facade) Delete(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, binding, key string) error {
	const op = "secret.Delete"
	sec, err := f.writable(ctx, op, ns, fn, binding)
	if err != nil {
		return err
	}
	if err := kvsvc.CheckKeyLimit(op, key); err != nil {
		return err
	}
	settle, qerr := f.quota.Admit(ctx, quota.Request{Subject: quota.Subject{Kind: v1.KindSecret, Namespace: ns, Name: sec.Name}, Deletes: true})
	err = f.entries.Delete(ctx, ns, sec.Name, key)
	if qerr == nil {
		settle(err == nil)
	}
	return err
}

// writable is bound, a Store that fn may write: a config Secret takes no workload's write, whatever a role grants
// (ADR-0379 Decision 2), and secret::write is asked as fn after the read of the Store's owner.
func (f *Facade) writable(ctx context.Context, op string, ns v1.NamespaceName, fn v1.WorkloadRef, binding string) (*v1.Secret, error) {
	sec, err := f.bound(ctx, op, ns, fn, binding)
	if err != nil {
		return nil, err
	}
	if !sec.IsStore() {
		return nil, secrets.ErrConfigReadOnly.Errorf(op, "secret %q holds configuration, which only a person changes", binding)
	}
	return sec, f.resolver.CheckWrite(ctx, secrets.WorkloadIdentity(fn.Kind, ns, fn.Name), ns, binding)
}

// bindings reads the current bindings of fn, a Function or a Job, which name what it may read and write (ADR-0249
// Decision 2, ADR-0351 Decision 2).
func (f *Facade) bindings(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef) (*v1.FunctionBindings, error) {
	const op = "secret.bindings"
	b, err := services.CallerBindings(ctx, f.store, ns, fn)
	if fault.KindOf(err) == fault.NotFound {
		return nil, secrets.ErrCallerMissing.Wrapf(err, op, "get %s in %s", fn, ns)
	}
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "get %s in %s", fn, ns)
	}
	return b, nil
}

func objectNames(names []v1.ObjectName) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = string(n)
	}
	return out
}
