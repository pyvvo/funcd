package secret

import (
	"context"
	"log/slog"
	"reflect"
	"slices"
	"time"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/health"
	"github.com/pyvvo/funcd/internal/platform/hold"
	kvsvc "github.com/pyvvo/funcd/internal/services/kv"
	"github.com/pyvvo/funcd/internal/store"
)

const (
	condReady v1.ConditionType = "Ready"
	// condEncrypted is False on a Store whose values this server keeps in plaintext (ADR-0379 Decision 5).
	condEncrypted v1.ConditionType = "Encrypted"
	// reasonUnencryptedAllowed is condEncrypted's: the server's configuration allows it.
	reasonUnencryptedAllowed = "UnencryptedAllowed"
)

// ReconcilerDeps configures the Stores' reconciler.
type ReconcilerDeps struct {
	Store  store.Store
	KV     kvsvc.PrefixManager // nil reclaims nothing
	Sealer Sealer
	// Health is the storage prober whose KV result sets Ready, as a KVStore's (ADR-0215); nil is always healthy.
	Health *health.Prober
	Hold   hold.Gate // nil is never held
	// QuarantinePeriod is storage.quarantineRetention, for the until of a log line.
	QuarantinePeriod time.Duration
	Now              func() time.Time // the quarantine's clock
	Logger           *slog.Logger
}

// Reconciler is the controller.Reconciler for KindSecret: a Store's status, and the end of its entries once its object
// is gone. A config Secret has no status, and gets no write.
type Reconciler struct {
	d ReconcilerDeps
	*kvsvc.Reclaimer
}

// NewReconciler builds the reconciler; the metastore and the clock are required.
func NewReconciler(d ReconcilerDeps) (*Reconciler, error) {
	if d.Store == nil || d.Now == nil {
		return nil, fault.Invalidf("secret.NewReconciler", "a store and a clock are required")
	}
	if d.Hold == nil {
		d.Hold = hold.Never
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	d.Logger = d.Logger.With("component", "services.secret.reconciler")
	space := Stores
	space.Copy = d.Sealer.Copy
	return &Reconciler{d: d, Reclaimer: kvsvc.NewReclaimer(space, d.Store, d.KV, d.QuarantinePeriod, d.Logger)}, nil
}

// Reconcile drops the entries of a Store that is gone, moves aside those of one whose name a config Secret took, and
// writes a Store's status when it changed.
func (r *Reconciler) Reconcile(ctx context.Context, req controller.Request) (controller.Result, error) {
	const op = "secret.Reconcile"
	obj, err := r.d.Store.Get(ctx, req.GVK, req.Namespace, req.Name)
	if fault.KindOf(err) == fault.NotFound {
		return controller.Result{}, r.reclaim(ctx, req.Namespace, req.Name, func() error {
			return r.d.KV.DropPrefix(Stores.Prefix(req.Namespace, req.Name))
		})
	}
	if err != nil {
		return controller.Result{}, fault.Wrapf(err, fault.KindOf(err), op, "get secret")
	}
	sec, ok := obj.(*v1.Secret)
	if !ok {
		return controller.Result{}, fault.Internalf(op, "object %s/%s is not a Secret", req.Namespace, req.Name)
	}
	if !sec.IsStore() {
		if r.d.Hold.Held() { // a held start keeps what a restore brought back (ADR-0206 Decision 6)
			return controller.Result{}, nil
		}
		return controller.Result{}, r.reclaim(ctx, req.Namespace, req.Name, func() error {
			return r.Move(ctx, req.Namespace, req.Name, r.d.Now())
		})
	}
	next := v1.SecretStatus{Status: r.status(sec)}
	if reflect.DeepEqual(next, sec.Status) {
		return controller.Result{}, nil
	}
	sec.Status = next
	if _, uerr := r.d.Store.Update(ctx, sec); uerr != nil {
		if fault.KindOf(uerr) == fault.Conflict {
			return controller.Result{}, nil // re-reconciled on the next watch event
		}
		return controller.Result{}, fault.Wrapf(uerr, fault.KindOf(uerr), op, "status write-back")
	}
	return controller.Result{}, nil
}

// reclaim runs end when the KV engine holds entries of Secret name: most Secrets hold none, and a prefix's drop stops
// the engine's other writes.
func (r *Reconciler) reclaim(ctx context.Context, ns v1.NamespaceName, name v1.ObjectName, end func() error) error {
	if r.d.KV == nil {
		return nil
	}
	keys, err := r.d.KV.List(ctx, Stores.Prefix(ns, name))
	if err == nil && len(keys) > 0 {
		err = end()
	}
	if err != nil {
		return fault.Wrapf(err, fault.KindOf(err), "secret.Reconcile", "reclaim the entries of %s/%s", ns, name)
	}
	return nil
}

// status is Store sec's: Pending while the server keeps no value (ADR-0379 Decision 5), else the KV probe's, with
// Encrypted False where the server keeps plaintext.
func (r *Reconciler) status(sec *v1.Secret) v1.Status {
	cur := sec.Status.Status
	if reason, message := r.d.Sealer.mode.blocked(); reason != "" {
		cur.Conditions = slices.Clone(cur.Conditions)
		cur.Phase, cur.ObservedGeneration = v1.PhasePending, sec.Generation
		cur.Conditions.Set(v1.Condition{Type: condReady, Status: v1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: sec.Generation})
	} else {
		cur = health.StoreStatus(cur, r.d.Health.Result(health.TargetKV), sec.Generation)
	}
	if r.d.Sealer.mode == ModePlain {
		cur.Conditions.Set(v1.Condition{Type: condEncrypted, Status: v1.ConditionFalse, Reason: reasonUnencryptedAllowed,
			Message:            "secrets.allowUnencryptedStores is true and secrets.encryptionKeyFile is not set: the server keeps this Store's values in plaintext",
			ObservedGeneration: sec.Generation})
		return cur
	}
	cur.Conditions = slices.DeleteFunc(cur.Conditions, func(c v1.Condition) bool { return c.Type == condEncrypted })
	return cur
}
