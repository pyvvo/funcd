package kv

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/store"
)

// Space is where the stores of one kind live in the KV engine: each store's keys under Root<ns>/<name>/, and what the
// quarantine keeps of them under Quarantine<ns>/<name>/<since>/. The first segment of a root is no DNS label, so no
// other kind's reclaim reads it as a store.
type Space struct {
	Kind             v1.Kind
	Root, Quarantine string
	// Holds reports whether obj, the object of Kind and of a store's name, is such a store; nil is always. A Secret
	// is one only with type Store (ADR-0379 Decision 9).
	Holds func(obj v1.Object) bool
	// Copy is stored, the value of a store's record, as the quarantine keeps or returns it; nil is as it is stored. A copy
	// it makes replaces every earlier version of its key, which another key may have sealed: a move that a stop cut left
	// one there (ADR-0380 Decision 5).
	Copy func(record string, stored []byte) ([]byte, error)
}

// KVStores is the KVStores' space (ADR-0072, ADR-0288 Decision 2).
//
//nolint:gochecknoglobals // a constant of a struct type
var KVStores = Space{Kind: v1.KindKVStore, Quarantine: ".quarantine/"}

// Prefix is the prefix of store name's keys.
func (s Space) Prefix(ns v1.NamespaceName, name v1.ObjectName) string {
	return s.Root + string(ns) + "/" + string(name) + "/"
}

// Record is the record of a store that key holds: key itself in the store, and the one that it was copied from in the
// quarantine; false for the state of a quarantined store, and for a key of another space.
func (s Space) Record(key string) (string, bool) {
	rest, quarantined := strings.CutPrefix(key, s.Quarantine)
	if !quarantined {
		return key, strings.HasPrefix(key, s.Root)
	}
	parts := strings.SplitN(rest, "/", 5) // <ns>/<name>/<since>/data/<key>
	if len(parts) < 5 || parts[3] != "data" {
		return "", false
	}
	return s.Root + parts[0] + "/" + parts[1] + "/" + parts[4], true
}

// Reclaimer reclaims the data of the stores of one Space whose object is gone.
type Reclaimer struct {
	space  Space
	store  store.Store
	kv     PrefixManager
	period time.Duration
	logger *slog.Logger
}

// NewReclaimer builds the reclaimer of space over the metastore and the KV engine; a nil kv reclaims nothing. period is
// how long the quarantine keeps a moved store, for the until of its log line; 0 logs none.
func NewReclaimer(space Space, st store.Store, kv PrefixManager, period time.Duration, logger *slog.Logger) *Reclaimer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Reclaimer{space: space, store: st, kv: kv, period: period, logger: logger}
}

// ReclaimDeleted moves into the quarantine the data of every store of the space whose object no longer exists
// (ADR-0288): a delete committed before a crash or a stop never reaches Reconcile's NotFound (issue #708, ADR-0170
// "also across a crash"), and a restore may bring back data its metastore names no object for. Run it before the
// controller and the control plane start, so no store of the same name is created meanwhile. It then writes kept
// each moving entry with nothing left to move.
func (r *Reclaimer) ReclaimDeleted(ctx context.Context, now time.Time) error {
	if r.kv == nil {
		return nil
	}
	deleted, err := r.Deleted(ctx)
	errs := []error{err}
	for _, d := range deleted {
		errs = append(errs, r.Move(ctx, d.Namespace, d.Name, now))
	}
	errs = append(errs, r.Quarantine().settle(ctx))
	return errors.Join(errs...)
}

// Move moves the data of store name, which has no object, into the quarantine.
func (r *Reclaimer) Move(ctx context.Context, ns v1.NamespaceName, name v1.ObjectName, now time.Time) error {
	e, err := r.Quarantine().Move(ctx, r.space.ref(ns, name), now)
	if err != nil {
		return err
	}
	attrs := []slog.Attr{slog.String("namespace", string(ns)), slog.String("name", string(name))}
	if r.period > 0 {
		attrs = append(attrs, slog.String("until", e.Until(r.period).Format(time.RFC3339)))
	}
	r.logger.LogAttrs(ctx, slog.LevelWarn, "moved the data of a "+string(r.space.Kind)+" with no object into the quarantine", attrs...)
	return nil
}

// exists reports whether store name of the space has its object.
func (r *Reclaimer) exists(ctx context.Context, ns v1.NamespaceName, name v1.ObjectName) (bool, error) {
	obj, err := r.store.Get(ctx, r.space.Kind.GVK(), ns, name)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		return false, nil
	case err != nil:
		return false, err
	}
	return r.space.Holds == nil || r.space.Holds(obj), nil
}

// Deleted lists each store of the space that holds data and whose object does not exist, what ReclaimDeleted would move
// (ADR-0206 Decision 6), with the errors of the lookups it could not make. A key whose first two segments under the
// root are not DNS labels belongs to another user of the KV substrate (the eventing watermarks, the quarantines) and is
// left alone.
func (r *Reclaimer) Deleted(ctx context.Context) ([]v1.ObjectRef, error) {
	const op = "services.kv.ReclaimDeleted"
	if r.kv == nil {
		return nil, nil
	}
	keys, err := r.kv.List(ctx, r.space.Root)
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "list keys")
	}
	checked := map[string]bool{}
	var out []v1.ObjectRef
	var errs []error
	for _, k := range keys {
		parts := strings.SplitN(strings.TrimPrefix(k, r.space.Root), "/", 3)
		if len(parts) < 3 {
			continue
		}
		ns, name := v1.NamespaceName(parts[0]), v1.ObjectName(parts[1])
		sp := r.space.Prefix(ns, name)
		if checked[sp] || ns.Validate() != nil || name.Validate() != nil {
			continue
		}
		checked[sp] = true
		ok, gerr := r.exists(ctx, ns, name)
		switch {
		case gerr != nil:
			errs = append(errs, fault.Wrapf(gerr, fault.KindOf(gerr), op, "get %s %s/%s", strings.ToLower(string(r.space.Kind)), ns, name))
		case !ok:
			out = append(out, v1.ObjectRef{Kind: r.space.Kind, Namespace: ns, Name: name})
		}
	}
	return out, errors.Join(errs...)
}
