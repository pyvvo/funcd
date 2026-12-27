// Package app is the App kind's server side (ADR-0199, F113): the app-parts admission, which admits each declared
// part as a direct write of it would be admitted, and the App reconciler, which writes the parts, reports one status
// and prunes what a new spec drops. The reconciler also stamps an AppRevision per changed spec and records its
// rollout, its deadline and the history (ADR-0200, F114), records each write-back of a hand edit and writes nothing
// while spec.paused is set (ADR-0212, F115). It writes the ConfigMaps the App defines under their hashed names and
// writes no part while a declared Secret or key is missing; app-parts refuses a part that names an undeclared Secret
// (ADR-0213, F116). It calls the App's hook Functions before its parts change and after a new revision is current,
// records each call on the AppRevision and resumes a failed one on Retry (ADR-0214, F117). It holds a revision until
// every App it requires is Ready at a matching version, and app-requires refuses the upgrade, rollback, delete or
// cycle that would break a started dependent (ADR-0219, F122). It never waits for its stacks: an engineless part not
// Ready, and a part that names a Secret one of its Jobs owns while that Secret lacks a key, are Lagging, which its
// Ready, switch and deadline leave out and its post-hooks and prune wait for (ADR-0357, F145). The owner GC removes
// the tree on App delete (internal/gc).
package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/gc"
	"github.com/pyvvo/funcd/internal/ownedstore"
	"github.com/pyvvo/funcd/internal/platform/clock"
	"github.com/pyvvo/funcd/internal/revhold"
	"github.com/pyvvo/funcd/internal/store"
)

const op = "app.Reconcile"

// Deps are the reconciler's dependencies; Store and Purger are required.
type Deps struct {
	Store store.Store
	// StoreKeys reports the keys a Store holds, for a declared one (ADR-0379 Decision 11); nil ⇒ no Store holds any.
	StoreKeys ownedstore.StoreKeys
	Purger    gc.BucketPurger
	Logger    *slog.Logger
	// Clock reads every time of the rollout record (ADR-0200); nil ⇒ clock.System().
	Clock clock.Clock
	// UpgradeTimeout is app.upgradeTimeout, the time from a stamp to its switch; 0 ⇒ 5m.
	UpgradeTimeout time.Duration
	// RevisionHistory is app.revisionHistory, the AppRevisions kept besides the current one; 0 ⇒ 10.
	RevisionHistory int
	// SupervisionPeriod is runtime.supervisionPeriod, the retry of a stopped pass or a blocked prune (ADR-0199
	// Decision 6, as the Workflow materializer); 0 ⇒ controller.SupervisionPeriod.
	SupervisionPeriod time.Duration
	// Hold is the platform hold (ADR-0206 Decision 6); nil ⇒ never held. A held pass writes nothing and no hook call
	// starts or is recorded (ADR-0214 Decision 8); the deadline reads its ReleasedAt (ADR-0212 Decision 6).
	Hold hold
	// NamespaceHold is the per-namespace hold (ADR-0222 Decision 8): an App of a held namespace is held as on a held
	// platform, and the deadline reads ReleasedAtIn of its namespace for ReleasedAt; nil ⇒ none held.
	NamespaceHold namespaceHold
	// Invoker calls the hook Functions (ADR-0214 Decision 5); nil ⇒ every call fails Unavailable "no invoker".
	Invoker Invoker
	// InvokeTimeout is invoke.defaultTimeout, a hook call's deadline when its Function sets no spec.timeout; 0 ⇒
	// v1.DefaultInvokeTimeout.
	InvokeTimeout time.Duration
	// Enqueue requeues an App once its hook call ended (ADR-0214 Decision 6); nil ⇒ none.
	Enqueue func(controller.Request)
}

// hold is ADR-0206's inline platform-hold interface: internal/app never imports the hold package (ADR-0212 Decision 8).
type hold interface {
	Held() bool
	ReleasedAt() time.Time
}

// namespaceHold is hold.NamespaceGate's methods, inline as hold is (ADR-0222 Decision 8).
type namespaceHold interface {
	HeldIn(ns v1.NamespaceName) bool
	ReleasedAtIn(ns v1.NamespaceName) time.Time
}

// Reconciler drives an App to its declared parts (controller.Reconciler). It keeps no state between passes: the
// rollout deadline is read from the AppRevision's status.startedAt.
type Reconciler struct {
	reader
	purger            gc.BucketPurger
	log               *slog.Logger
	clock             clock.Clock
	upgradeTimeout    time.Duration
	revisionHistory   int
	supervisionPeriod time.Duration
	hold              hold
	nsHold            namespaceHold
	invoker           Invoker
	invokeTimeout     time.Duration
	enqueue           func(controller.Request)
	calls             *calls
}

// NewReconciler builds the App reconciler.
func NewReconciler(d Deps) (*Reconciler, error) {
	const op = "app.NewReconciler"
	switch {
	case d.Store == nil:
		return nil, fault.Invalidf(op, "store is required")
	case d.Purger == nil:
		return nil, fault.Invalidf(op, "bucket purger is required")
	case d.UpgradeTimeout < 0:
		return nil, fault.Invalidf(op, "upgrade timeout %s is negative", d.UpgradeTimeout)
	case d.RevisionHistory < 0:
		return nil, fault.Invalidf(op, "revision history %d is negative", d.RevisionHistory)
	case d.SupervisionPeriod < 0:
		return nil, fault.Invalidf(op, "supervision period %s is negative", d.SupervisionPeriod)
	case d.InvokeTimeout < 0:
		return nil, fault.Invalidf(op, "invoke timeout %s is negative", d.InvokeTimeout)
	}
	log := d.Logger
	if log == nil {
		log = slog.Default()
	}
	clk := d.Clock
	if clk == nil {
		clk = clock.System()
	}
	return &Reconciler{
		reader:            reader{store: d.Store, keys: d.StoreKeys},
		purger:            d.Purger,
		log:               log.With("component", "app"),
		clock:             clk,
		upgradeTimeout:    cmp.Or(d.UpgradeTimeout, defaultUpgradeTimeout),
		revisionHistory:   cmp.Or(d.RevisionHistory, defaultRevisionHistory),
		supervisionPeriod: cmp.Or(d.SupervisionPeriod, controller.SupervisionPeriod),
		hold:              d.Hold,
		nsHold:            d.NamespaceHold,
		invoker:           d.Invoker,
		invokeTimeout:     cmp.Or(d.InvokeTimeout, v1.DefaultInvokeTimeout),
		enqueue:           d.Enqueue,
		calls:             &calls{held: make(map[v1.ObjectRef]bool)},
	}, nil
}

// entry is one section entry: its field path, its kind, the object it names (its name or its ref), its deletion, and
// for an addons entry that declares one, the add-on's kind, which its lines name (ADR-0337 Decision 3).
type entry struct {
	path     string
	kind     v1.Kind
	name     v1.ObjectName
	ref      bool
	deletion v1.DeletionPolicy
	shown    v1.Kind
}

func (e entry) key(ns v1.NamespaceName) v1.ObjectRef {
	return v1.ObjectRef{Kind: e.kind, Namespace: ns, Name: e.name}
}

// shownKind is the kind e's lines name: the stored object's (shownKind), else the add-on kind e declares, else e's.
func (e entry) shownKind(obj v1.Object) v1.Kind {
	if obj != nil {
		return shownKind(obj)
	}
	return cmp.Or(e.shown, e.kind)
}

// shownKind is the kind a line names for obj: an add-on object's add-on kind, not the AddonObject it is stored as
// (ADR-0337 Decision 3), else obj's kind.
func shownKind(obj v1.Object) v1.Kind {
	if o, ok := obj.(*v1.AddonObject); ok && o.AddonKind() != "" {
		return v1.Kind(o.AddonKind())
	}
	return obj.GroupVersionKind().Kind
}

// entries lists every section entry of a in section order (Decision 2), configMaps first, a defined one under its
// stored name (ADR-0213 Decisions 2 and 4).
func entries(a *v1.App) []entry {
	var out []entry
	add := func(section string, kind v1.Kind, i int, name, ref v1.ObjectName, deletion v1.DeletionPolicy) {
		out = append(out, entry{path: fmt.Sprintf("spec.%s[%d]", section, i), kind: kind, name: cmp.Or(name, ref), ref: ref != "", deletion: deletion})
	}
	s := &a.Spec
	for i, e := range s.ConfigMaps {
		name := e.Name
		if e.Ref == "" {
			name = v1.AppConfigMapName(e.Name, e.ConfigMapSpec)
		}
		add("configMaps", v1.KindConfigMap, i, name, e.Ref, "")
	}
	for i, e := range s.KV {
		add("kv", v1.KindKVStore, i, e.Name, e.Ref, e.Deletion)
	}
	for i, e := range s.Buckets {
		add("buckets", v1.KindBucket, i, e.Name, e.Ref, e.Deletion)
	}
	for i, e := range s.SQL {
		add("sql", v1.KindSQLDatabase, i, e.Name, e.Ref, e.Deletion)
	}
	for i, d := range s.Secrets {
		if d.Defines() {
			add("secrets", v1.KindSecret, i, d.Name, "", d.Deletion)
		}
	}
	for i, e := range s.OIDCClients {
		add("oidcClients", v1.KindOIDCClient, i, e.Name, e.Ref, "")
	}
	for i, e := range s.Addons {
		add("addons", v1.KindAddonObject, i, e.Name, e.Ref, "")
		out[len(out)-1].shown = v1.Kind(e.Kind)
	}
	for i, e := range s.Functions {
		add("functions", v1.KindFunction, i, e.Name, e.Ref, "")
	}
	for i, e := range s.Jobs {
		add("jobs", v1.KindJob, i, e.Name, e.Ref, "")
	}
	for i, e := range s.Workflows {
		add("workflows", v1.KindWorkflow, i, e.Name, e.Ref, "")
	}
	for i, e := range s.EventSources {
		add("eventSources", v1.KindEventSource, i, e.Name, e.Ref, "")
	}
	for i, e := range s.Sensors {
		add("sensors", v1.KindSensor, i, e.Name, e.Ref, "")
	}
	for i, e := range s.Routes {
		add("routes", v1.KindRoute, i, e.Name, e.Ref, "")
	}
	for i, e := range s.Sites {
		add("sites", v1.KindSite, i, e.Name, e.Ref, "")
	}
	for i, e := range s.Lakes {
		add("lakes", v1.KindLake, i, e.Name, e.Ref, "")
	}
	for i, e := range s.BackupSchedules {
		add("backupSchedules", v1.KindBackupSchedule, i, e.Name, e.Ref, "")
	}
	return out
}

// sectionKinds is the kind of every App section: the children of gc.Pairs' App pairs (Decision 7) but AppRevision,
// a record, so prune never deletes one (ADR-0200 Decision 7).
func sectionKinds() []v1.Kind {
	var out []v1.Kind
	for _, p := range gc.Pairs() {
		if p.Owner == v1.KindApp && p.Child != v1.KindAppRevision {
			out = append(out, p.Child)
		}
	}
	return out
}

func keyOf(o v1.Object) v1.ObjectRef {
	m := o.GetObjectMeta()
	return v1.ObjectRef{Kind: o.GroupVersionKind().Kind, Namespace: m.Namespace, Name: m.Name}
}

// stop is the reason a pass wrote no further part: ChildNotOwned or ChildInvalid (Decision 4), or SecretNotFound or
// SecretKeyMissing (ADR-0213 Decision 8), naming the object, or RequirementNotMet (ADR-0219 Decision 3), naming none.
// shown is the kind its lines name when it is not part's, an add-on object's add-on kind.
type stop struct {
	reason string
	part   v1.ObjectRef
	shown  v1.Kind
	detail string
}

// named is the part as the stop's lines name it.
func (s *stop) named() v1.ObjectRef {
	k := s.part
	if s.shown != "" {
		k.Kind = s.shown
	}
	return k
}

// msg is "<Kind>/<Name>: <detail>", or the detail alone when the stop names no part.
func (s *stop) msg() string {
	if s.part == (v1.ObjectRef{}) {
		return s.detail
	}
	return fmt.Sprintf("%s: %s", partName(s.named()), s.detail)
}

// Reconcile stamps an AppRevision when the spec changed, checks that the App owns every part that exists, writes the
// parts that are absent or differ, recording each self-heal, reads each part's readiness, notes the end of a part's
// wait, calls the latest revision's due hook, derives the rollout record, prunes the dropped objects it controls once
// the latest revision is current, its post-hooks are done and no part lags, writes the App's status, then each changed
// AppRevision status, and trims the history. While the latest revision's pre-hooks are not done, it writes only what
// they need (ADR-0214 Decision 4). A revision waits, writing no part, until every App it requires is met (ADR-0219). A
// held pass writes nothing (ADR-0206 Decision 6); a paused App gets only its Paused condition (ADR-0212).
func (r *Reconciler) Reconcile(ctx context.Context, req controller.Request) (controller.Result, error) {
	if r.held(req.Namespace) {
		return controller.Result{RequeueAfter: r.supervisionPeriod}, nil
	}
	obj, err := r.store.Get(ctx, v1.KindApp.GVK(), req.Namespace, req.Name)
	if fault.KindOf(err) == fault.NotFound {
		return controller.Result{}, nil // the owner GC collects the tree (Decision 7)
	}
	if err != nil {
		return controller.Result{}, fault.Wrapf(err, fault.KindOf(err), op, "get app %s/%s", req.Namespace, req.Name)
	}
	a := obj.(*v1.App)
	if a.Spec.Paused {
		return r.paused(ctx, a)
	}
	r.resume(a)
	r.calls.bind(ctx)
	busy := r.calls.busy(appKey(a.Namespace, a.Name))
	rq, err := r.requirements(ctx, a)
	if err != nil {
		return controller.Result{}, err
	}
	a.Status.Requires, a.Status.RequiredBy = rq.states, rq.requiredBy
	revs, err := r.revisions(ctx, a)
	if err != nil {
		return controller.Result{}, err
	}
	revs, halt, err := r.stamp(ctx, a, revs, rq.unmet == "")
	if err != nil {
		return controller.Result{}, err
	}
	if halt == nil {
		var requeue bool
		if halt, requeue, err = r.wait(ctx, a, revs, rq); err != nil || requeue {
			return controller.Result{Requeue: requeue}, err
		}
	}
	stored := statuses(revs)
	var latest *v1.AppRevision
	if len(revs) > 0 {
		latest = revs[len(revs)-1]
	}
	current := latest != nil && latest.Name == a.Status.CurrentRevision
	ents := entries(a)
	writes := ents
	if latest != nil && !current && firstPending(latest, pointPreApply) != nil {
		writes = preHookParts(a, ents)
	}
	objs := make(map[v1.ObjectRef]v1.Object, len(ents))
	waiting := make(map[v1.ObjectRef]string)
	halt, wrote, healed, err := r.apply(ctx, a, ents, writes, objs, waiting, halt, healing(revs, stored))
	if errors.Is(err, errAppGone) {
		return controller.Result{}, nil // the owner GC collects the tree (Decision 7)
	}
	if err != nil {
		return controller.Result{}, err
	}
	if len(healed) > 0 {
		k := healed[len(healed)-1]
		a.Status.LastSelfHeal = &v1.AppSelfHeal{Kind: k.Kind, Name: k.Name, At: v1.NewTimestamp(r.clock.Now())}
	}
	for _, e := range ents {
		if e.ref {
			if objs[e.key(a.Namespace)], err = r.get(ctx, e.kind, a.Namespace, e.name); err != nil {
				return controller.Result{}, err
			}
		}
	}
	steps, err := r.stepFunctions(ctx, a.Namespace, objs)
	if err != nil {
		return controller.Result{}, err
	}
	var latestName v1.ObjectName
	if latest != nil {
		latestName = latest.Name
	}
	children := readiness(a, ents, objs, steps, halt, latestName, waiting)
	if latest != nil && latest.Status.Phase == v1.PhaseDeploying && lagEnded(a.Status.Children, children) {
		ended := v1.NewTimestamp(r.clock.Now())
		a.Status.LagEndedAt = &ended // stored with the children that drop the Lagging line (ADR-0357 Decision 3)
	}
	hp, err := r.hooks(ctx, a, latest, current, objs, children, halt, wrote, busy)
	if err != nil {
		return controller.Result{}, err
	}
	left, switched := r.settle(ctx, a, revs, children, halt, wrote, hp)
	dropped, err := r.dropped(ctx, a, ents)
	if err != nil {
		return controller.Result{}, err
	}
	current = latest != nil && latest.Name == a.Status.CurrentRevision
	var pruning []v1.AppChild
	if current && halt == nil && wrote == nil && !anyPending(children) && !anyLagging(children) && firstPending(latest, pointPostApply) == nil {
		pruning, err = r.prune(ctx, a, dropped)
		if err != nil {
			return controller.Result{}, err
		}
	} else {
		reason := ""
		if !current {
			reason = reasonNotCurrent
		}
		for _, o := range dropped {
			pruning = append(pruning, pruningChild(o, reason))
		}
	}
	res, written, err := r.publish(ctx, a, revs, children, pruning, halt, left, hp)
	if err != nil || !written {
		return res, err
	}
	if switched && hasHooks(latest.Spec.Spec) {
		res = controller.Result{Requeue: true} // the next pass reads the switch and calls the post-hooks (ADR-0214 Decision 4)
	}
	return res, r.record(ctx, a, revs, stored)
}

// paused is the pass of a paused App (ADR-0212 Decision 4): it reads only the App, sets Paused True SpecPaused and
// writes the App status, which the store coalesces when unchanged. It stamps, writes, prunes and fails nothing, and
// requeues nothing: a resume is an App update, which the App's watch brings. A Conflict is left to that next pass.
func (r *Reconciler) paused(ctx context.Context, a *v1.App) (controller.Result, error) {
	r.setCondition(&a.Status.Conditions, v1.Condition{
		Type: condPaused, Status: v1.ConditionTrue, Reason: reasonPaused, Message: messagePaused, ObservedGeneration: a.Generation,
	})
	if _, err := r.store.Update(ctx, a); err != nil && fault.KindOf(err) != fault.Conflict {
		return controller.Result{}, fault.Wrapf(err, fault.KindOf(err), op, "update app status %s/%s", a.Namespace, a.Name)
	}
	return controller.Result{}, nil
}

// resume sets Paused False Resumed on the first pass not paused that finds it True (ADR-0212 Decision 5), before the
// stamp, so the deadline reads the resume; the pass's App status write stores it.
func (r *Reconciler) resume(a *v1.App) {
	if c, ok := a.Status.Conditions.Get(condPaused); ok && c.Status == v1.ConditionTrue {
		r.setCondition(&a.Status.Conditions, v1.Condition{Type: condPaused, Status: v1.ConditionFalse, Reason: reasonResumed, ObservedGeneration: a.Generation})
	}
}

// healing reports whether the latest revision's Applied was True before the pass (ADR-0212 Decision 1): only then is
// the write of a part that is absent or whose spec differs a self-heal. A stamped revision has no Applied yet.
func healing(revs []*v1.AppRevision, stored map[v1.ObjectName]v1.AppRevisionStatus) bool {
	if len(revs) == 0 {
		return false
	}
	c, ok := stored[revs[len(revs)-1].Name].Conditions.Get(condApplied)
	return ok && c.Status == v1.ConditionTrue
}

// apply reads every declared part, stops with ChildNotOwned before any write when one is not this App's, then with the
// Secret check's stop (ADR-0213 Decision 8), then writes each part of writes, in its order, that is absent or whose
// spec, owner references or resource group differ: every entry in section order, or what the pre-hooks need (ADR-0214
// Decision 4). A write the store refuses stops the pass with ChildInvalid. A pass the stamp stopped (halt) reads the
// parts and writes none. objs gains each part's stored object, nil when absent; wrote is the first part written, nil
// when none was. waiting gains, once the Secret check ran, each part that waits for a Secret it lets through, with its
// Lagging reason, and no write creates or updates such a part (ADR-0357 Decision 2). When heal is set, each write of a
// part that was absent or whose spec differed is a self-heal (ADR-0212 Decision 1), unless it ends that part's wait
// (ADR-0357 Decision 2); a self-heal is logged right after the write and returned, in write order.
func (r *Reconciler) apply(ctx context.Context, a *v1.App, ents, writes []entry, objs map[v1.ObjectRef]v1.Object,
	waiting map[v1.ObjectRef]string, halt *stop, heal bool) (*stop, *v1.ObjectRef, []v1.ObjectRef, error) {
	if err := r.readParts(ctx, a, ents, objs); err != nil {
		return nil, nil, nil, err
	}
	if halt != nil {
		return halt, nil, nil, nil
	}
	if s := notOwned(a, ents, objs); s != nil {
		return s, nil, nil, nil
	}
	s, through, err := r.checkSecrets(ctx, a)
	if err != nil {
		return nil, nil, nil, err
	}
	maps.Copy(waiting, waitingParts(a, through))
	if s != nil {
		return s, nil, nil, nil
	}
	parts := partsOf(a)
	var wrote *v1.ObjectRef
	var healed []v1.ObjectRef
	for _, e := range writes {
		if e.ref {
			continue
		}
		k := e.key(a.Namespace)
		if _, wait := waiting[k]; wait {
			continue
		}
		ends := endsWait(a, e.shownKind(objs[k]), e.name)
		written, changed, drift, err := r.write(ctx, desired(a, parts, e), objs[k])
		switch fault.KindOf(err) {
		case "":
			if changed && objs[k] == nil {
				if err := r.undoIfAppGone(ctx, a, written); err != nil {
					return nil, nil, nil, err
				}
			}
			objs[k] = written
			if changed && wrote == nil {
				shown := v1.ObjectRef{Kind: e.shownKind(written), Namespace: k.Namespace, Name: k.Name}
				wrote = &shown
			}
			if changed && drift && heal && !ends {
				healed = append(healed, k)
				r.log.InfoContext(ctx, "self-healed", "kind", k.Kind, "namespace", k.Namespace, "name", k.Name, "app", a.Name)
			}
		case fault.Invalid, fault.PayloadTooLarge:
			return &stop{reason: reasonChildInvalid, part: k, shown: e.shownKind(objs[k]), detail: err.Error()}, wrote, healed, nil
		default:
			return nil, nil, nil, fault.Wrapf(err, fault.KindOf(err), op, "write %s of app %s/%s", partName(k), a.Namespace, a.Name)
		}
	}
	return nil, wrote, healed, nil
}

// errAppGone ends a pass whose App was deleted, or replaced under another UID, after the pass read it.
var errAppGone = errors.New("app deleted during the pass")

// undoIfAppGone deletes a part this pass just created when its App is gone by now, and returns errAppGone. A pass that
// read the App before its delete would otherwise write back a part the owner GC already collected (ADR-0170), which
// stays until the GC's next sweep. A delete after this check fires the GC after the create, so it finds the part.
func (r *Reconciler) undoIfAppGone(ctx context.Context, a *v1.App, created v1.Object) error {
	cur, err := r.store.Get(ctx, v1.KindApp.GVK(), a.Namespace, a.Name)
	switch {
	case err == nil && cur.GetObjectMeta().UID == a.UID:
		return nil
	case err != nil && fault.KindOf(err) != fault.NotFound:
		return fault.Wrapf(err, fault.KindOf(err), op, "get app %s/%s", a.Namespace, a.Name)
	}
	m := created.GetObjectMeta()
	if err := r.store.Delete(ctx, created.GroupVersionKind(), m.Namespace, m.Name, m.ResourceVersion); err != nil && fault.KindOf(err) != fault.NotFound {
		return fault.Wrapf(err, fault.KindOf(err), op, "delete %s/%s of a deleted app", created.GroupVersionKind().Kind, m.Name)
	}
	r.log.InfoContext(ctx, "deleted a part of a deleted app", "kind", created.GroupVersionKind().Kind, "namespace", m.Namespace, "name", m.Name, "app", a.Name)
	return errAppGone
}

// readParts reads the stored object of each entry that is not a ref into objs, nil when absent.
func (r reader) readParts(ctx context.Context, a *v1.App, ents []entry, objs map[v1.ObjectRef]v1.Object) error {
	for _, e := range ents {
		if e.ref {
			continue
		}
		cur, err := r.get(ctx, e.kind, a.Namespace, e.name)
		if err != nil {
			return err
		}
		objs[e.key(a.Namespace)] = cur
	}
	return nil
}

// notOwned is the ChildNotOwned stop of the first declared part, in section order, that exists and is not this App's
// (Decision 4), nil when there is none.
func notOwned(a *v1.App, ents []entry, objs map[v1.ObjectRef]v1.Object) *stop {
	for _, e := range ents {
		k := e.key(a.Namespace)
		if cur := objs[k]; !e.ref && cur != nil && !owned(a, cur) {
			s := notOwnedStop(a, k)
			s.shown = shownKind(cur)
			return s
		}
	}
	return nil
}

func notOwnedStop(a *v1.App, k v1.ObjectRef) *stop {
	return &stop{reason: reasonChildNotOwned, part: k, detail: "exists and is not owned by App/" + string(a.Name)}
}

// partsOf maps each declared part of a to its object (App.Parts).
func partsOf(a *v1.App) map[v1.ObjectRef]v1.Object {
	parts := make(map[v1.ObjectRef]v1.Object)
	for _, p := range a.Parts() {
		parts[keyOf(p)] = p
	}
	return parts
}

// desired is e's part as a write stores it: its declared object with the owner references of Decision 7.
func desired(a *v1.App, parts map[v1.ObjectRef]v1.Object, e entry) v1.Object {
	d := parts[e.key(a.Namespace)]
	d.GetObjectMeta().OwnerReferences = ownerRefs(a, e.kind, e.deletion)
	return d
}

// checkSecrets returns the stop of the first gap Decision 2 does not let through (ADR-0357), and the Secrets it does,
// by name: the stop of the first declared Secret of the App's namespace that is missing (SecretNotFound) or lacks a
// declared key (SecretKeyMissing, naming the first missing key), nil when every one is complete (ADR-0213 Decision 8),
// but a Store that lacks a key and whose owner is a Job the App's jobs name, by name or by ref, stops no pass, whether
// it exists yet or not. It reads through the check every declarer shares (ownedstore.SecretGaps) and tests key
// membership only, so no value enters a stop, a status or a log line. It only reads.
func (r reader) checkSecrets(ctx context.Context, a *v1.App) (*stop, map[v1.ObjectName]ownedstore.SecretGap, error) {
	gaps, err := ownedstore.SecretGaps(ctx, r.store, r.keys, a.Namespace, a.Spec.Secrets)
	if err != nil {
		return nil, nil, err
	}
	var halt *stop
	through := make(map[v1.ObjectName]ownedstore.SecretGap)
	for _, gap := range gaps {
		if gap.Key != "" && gap.Owner.Kind == v1.KindJob && slices.ContainsFunc(a.Spec.Jobs, func(j v1.AppJob) bool {
			return cmp.Or(j.Name, j.Ref) == gap.Owner.Name
		}) {
			through[gap.Name] = gap
			continue
		}
		if halt != nil {
			continue
		}
		halt = &stop{reason: gap.Reason(), part: v1.ObjectRef{Kind: v1.KindSecret, Namespace: a.Namespace, Name: gap.Name}}
		if gap.Key == "" {
			halt.detail = "no such Secret in the namespace"
		} else {
			halt.detail = "lacks the declared key " + gap.Key
		}
	}
	return halt, through, nil
}

// waitingParts are the parts that wait for a Secret the Secret check lets through (through), each with its Lagging
// reason, SecretKeyMissing: Secret/<name> <key>, for the first such Secret it names (ADR-0357 Decision 2): every
// defined part namedSecrets walks that names one, but the Job that owns that Secret and the pre-hook Functions, which
// are written as before (ADR-0214 Decision 4).
func waitingParts(a *v1.App, through map[v1.ObjectName]ownedstore.SecretGap) map[v1.ObjectRef]string {
	out := make(map[v1.ObjectRef]string)
	if len(through) == 0 {
		return out
	}
	pre := make(map[v1.ObjectName]bool)
	for _, h := range hooksOf(a.Spec, pointPreApply) {
		pre[h.Function] = true
	}
	_ = namedSecrets(a, func(_ string, _ v1.Kind, k v1.ObjectRef, secrets []v1.ObjectName) error {
		if _, seen := out[k]; seen || k.Name == "" || k.Kind == v1.KindFunction && pre[k.Name] {
			return nil
		}
		for _, n := range secrets {
			if gap, ok := through[n]; ok && (k.Kind != v1.KindJob || k.Name != gap.Owner.Name) {
				out[k] = fmt.Sprintf("%s: Secret/%s %s", ownedstore.ReasonSecretKeyMissing, gap.Name, gap.Key)
				return nil
			}
		}
		return nil
	})
	return out
}

// endsWait reports whether the App's stored status lists the part kind/name Lagging for a Secret's key (ADR-0357
// Decision 2): the write that ends that wait, the first after it, is no self-heal.
func endsWait(a *v1.App, kind v1.Kind, name v1.ObjectName) bool {
	return slices.ContainsFunc(a.Status.Children, func(c v1.AppChild) bool {
		return waitsForKey(c) && sameLine(c, kind, name)
	})
}

// waitsForKey reports a part that lags for a key of a Store that one of the App's Jobs writes (ADR-0357 Decision 2).
func waitsForKey(c v1.AppChild) bool {
	return c.State == v1.AppChildLagging && strings.HasPrefix(c.Reason, ownedstore.ReasonSecretKeyMissing+": ")
}

// write creates desired, or updates cur with desired's spec, owner references and resource group when one of them
// differs, and reports whether it wrote and whether the part was absent or its spec differed (drift), not only its
// references or group. It never writes a part's status: an update carries cur's.
func (r *Reconciler) write(ctx context.Context, desired, cur v1.Object) (obj v1.Object, wrote, drift bool, err error) {
	changed, drift, err := differs(desired, cur)
	switch {
	case err != nil:
		return nil, false, false, err
	case !changed:
		return cur, false, false, nil
	case cur == nil:
		obj, err = r.store.Create(ctx, desired)
		return obj, err == nil, true, err
	}
	dm, cm := desired.GetObjectMeta(), cur.GetObjectMeta()
	spec(cur).Set(spec(desired))
	cm.OwnerReferences, cm.ResourceGroup = dm.OwnerReferences, dm.ResourceGroup
	obj, err = r.store.Update(ctx, cur)
	return obj, err == nil, drift, err
}

// differs is write's predicate: desired is written over cur when cur is absent or its spec, owner references or
// resource group differ; drift when cur is absent or its spec differs.
func differs(desired, cur v1.Object) (changed, drift bool, err error) {
	if cur == nil {
		return true, true, nil
	}
	same, err := sameSpec(desired, cur)
	if err != nil {
		return false, false, err
	}
	dm, cm := desired.GetObjectMeta(), cur.GetObjectMeta()
	return !same || !slices.Equal(dm.OwnerReferences, cm.OwnerReferences) || dm.ResourceGroup != cm.ResourceGroup, !same, nil
}

// spec is the Spec field of a part: every section kind has one.
func spec(o v1.Object) reflect.Value { return reflect.ValueOf(o).Elem().FieldByName("Spec") }

// sameSpec compares the specs as the store does, by their JSON.
func sameSpec(a, b v1.Object) (bool, error) {
	ja, err := json.Marshal(spec(a).Interface())
	if err != nil {
		return false, fault.Wrapf(err, fault.Internal, op, "marshal spec")
	}
	jb, err := json.Marshal(spec(b).Interface())
	if err != nil {
		return false, fault.Wrapf(err, fault.Internal, op, "marshal spec")
	}
	return string(ja) == string(jb), nil
}

// reader is the store reads the pass and the Planner share (ADR-0220 Decision 5).
type reader struct {
	store store.Store
	keys  ownedstore.StoreKeys
}

func (r reader) get(ctx context.Context, kind v1.Kind, ns v1.NamespaceName, name v1.ObjectName) (v1.Object, error) {
	obj, err := r.store.Get(ctx, kind.GVK(), ns, name)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		return nil, nil
	case err != nil:
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "get %s/%s in %q", kind, name, ns)
	}
	return obj, nil
}

// controllerRef is the App's controller reference (Decision 7).
func controllerRef(a *v1.App) v1.OwnerReference {
	return v1.OwnerReference{
		ObjectRef:          v1.ObjectRef{Kind: v1.KindApp, Namespace: a.Namespace, Name: a.Name},
		UID:                a.UID,
		Controller:         true,
		BlockOwnerDeletion: true,
	}
}

// ownerRefs re-derives a part's references from its deletion and the App's current UID (Decision 7): a store carries
// the marker, and the controller reference only on deletion: delete; any other part carries the controller reference.
func ownerRefs(a *v1.App, kind v1.Kind, deletion v1.DeletionPolicy) []v1.OwnerReference {
	if !isStore(kind) {
		return []v1.OwnerReference{controllerRef(a)}
	}
	return ownedstore.Refs(a, deletion)
}

// isStore reports a kind whose parts hold data; an App's only Secret part is a Store (ADR-0379 Decision 8).
func isStore(kind v1.Kind) bool {
	return kind == v1.KindKVStore || kind == v1.KindBucket || kind == v1.KindSQLDatabase || kind == v1.KindSecret
}

// owned reports whether the App may write obj (Decision 4): a store needs this incarnation's marker; another part a
// controller reference naming the App's kind and name, any UID, so a re-created App takes back its parts.
func owned(a *v1.App, obj v1.Object) bool {
	refs := obj.GetObjectMeta().OwnerReferences
	if isStore(obj.GroupVersionKind().Kind) {
		return ownedstore.Marked(refs, a)
	}
	c, ok := v1.ControllerOf(refs)
	return ok && c.Kind == v1.KindApp && c.Name == a.Name
}

// controls reports whether obj's controller reference names this App's UID; a store needs the marker too, as the GC
// requires (Decision 7).
func controls(a *v1.App, obj v1.Object) bool {
	refs := obj.GetObjectMeta().OwnerReferences
	return v1.ControlledBy(refs, v1.KindApp, a.UID) && (!isStore(obj.GroupVersionKind().Kind) || ownedstore.Marked(refs, a))
}

// dropped lists the objects this App controls that no entry names, in gc.Pairs' order: users before stores.
func (r reader) dropped(ctx context.Context, a *v1.App, ents []entry) ([]v1.Object, error) {
	named := make(map[v1.ObjectRef]bool, len(ents))
	for _, e := range ents {
		named[e.key(a.Namespace)] = true
	}
	var out []v1.Object
	for _, kind := range sectionKinds() {
		res, err := r.store.List(ctx, kind.GVK(), store.ListOptions{Namespace: a.Namespace})
		if err != nil {
			return nil, fault.Wrapf(err, fault.KindOf(err), op, "list %s in %q", kind, a.Namespace)
		}
		for _, o := range res.Items {
			if !named[keyOf(o)] && controls(a, o) {
				out = append(out, o)
			}
		}
	}
	return out, nil
}

// prune deletes each dropped object at its resourceVersion, a Bucket through gc.DeleteBucket and an add-on object
// through gc.DeleteAddonObject, which holds an engineless one with deletion: delete (Decision 6, ADR-0345 Decision 6).
// It keeps a Function an open run holds (RunHeld), every other dropped part while a dropped engineless part still
// exists (InUse, ADR-0345 Decision 8), and then, counting kept objects as not deleted, anything an object it does not
// delete still uses (InUse). It returns the objects left, as Pruning children.
func (r *Reconciler) prune(ctx context.Context, a *v1.App, dropped []v1.Object) ([]v1.AppChild, error) {
	kept := make(map[v1.ObjectRef]string)
	engineless, err := gc.EnginelessParts(ctx, r.store, dropped)
	if err != nil {
		return nil, err
	}
	if len(engineless) > 0 {
		first := partName(v1.ObjectRef{Kind: v1.Kind(engineless[0].Spec.Kind), Name: engineless[0].Name})
		for _, o := range dropped {
			if !slices.ContainsFunc(engineless, func(e *v1.AddonObject) bool { return keyOf(e) == keyOf(o) }) {
				kept[keyOf(o)] = fmt.Sprintf("%s: %s", reasonInUse, first)
			}
		}
	}
	var holds revhold.Holds
	for _, o := range dropped {
		if _, ok := o.(*v1.Function); !ok {
			continue
		}
		if holds == nil {
			var err error
			if holds, err = revhold.Held(ctx, r.store, a.Namespace); err != nil {
				return nil, err
			}
		}
		if m := o.GetObjectMeta(); holds.Function(m.Name, m.UID) {
			kept[keyOf(o)] = reasonRunHeld
		}
	}
	deleting := func(u v1.Object) bool {
		k := keyOf(u)
		_, keep := kept[k]
		return !keep && slices.ContainsFunc(dropped, func(o v1.Object) bool { return keyOf(o) == k })
	}
	for changed := true; changed; {
		changed = false
		for _, o := range dropped {
			if _, keep := kept[keyOf(o)]; keep {
				continue
			}
			user, used, err := gc.InUse(ctx, r.store, o, deleting)
			if err != nil {
				return nil, err
			}
			if used {
				kept[keyOf(o)] = fmt.Sprintf("%s: %s", reasonInUse, partName(user))
				changed = true
			}
		}
	}
	var out []v1.AppChild
	for _, o := range dropped {
		k := keyOf(o)
		if reason, keep := kept[k]; keep {
			out = append(out, pruningChild(o, reason))
			continue
		}
		held, err := r.remove(ctx, o)
		switch fault.KindOf(err) {
		case "", fault.NotFound:
			if held {
				out = append(out, pruningChild(o, reasonDeleting))
				continue
			}
			r.log.InfoContext(ctx, "pruned", "kind", k.Kind, "namespace", k.Namespace, "name", k.Name, "app", a.Name)
		case fault.Conflict:
			out = append(out, pruningChild(o, "")) // changed since it was listed: judged again on the requeue
		default:
			return nil, fault.Wrapf(err, fault.KindOf(err), op, "prune %s of app %s/%s", partName(k), a.Namespace, a.Name)
		}
	}
	return out, nil
}

// remove deletes o, a dropped part; an engineless add-on object with deletion: delete is held and stays a Pruning
// child until its Function has destroyed what it holds (ADR-0345 Decision 6).
func (r *Reconciler) remove(ctx context.Context, o v1.Object) (bool, error) {
	switch x := o.(type) {
	case *v1.Bucket:
		return false, gc.DeleteBucket(ctx, r.store, r.purger, x)
	case *v1.AddonObject:
		held, err := gc.DeleteAddonObject(ctx, r.store, x)
		return held != nil, err
	}
	m := o.GetObjectMeta()
	return false, r.store.Delete(ctx, o.GroupVersionKind(), m.Namespace, m.Name, m.ResourceVersion)
}

func pruningChild(o v1.Object, reason string) v1.AppChild {
	return v1.AppChild{Kind: shownKind(o), Name: o.GetObjectMeta().Name, State: v1.AppChildPruning, Reason: reason}
}

// stepFunctions reads the step Functions of every Workflow part in objs, by name; an absent one maps to nil.
func (r *Reconciler) stepFunctions(ctx context.Context, ns v1.NamespaceName, objs map[v1.ObjectRef]v1.Object) (map[v1.ObjectName]*v1.Function, error) {
	steps := map[v1.ObjectName]*v1.Function{}
	for _, obj := range objs {
		w, ok := obj.(*v1.Workflow)
		if !ok {
			continue
		}
		for _, name := range stepFunctions(w) {
			if _, seen := steps[name]; seen {
				continue
			}
			o, err := r.get(ctx, v1.KindFunction, ns, name)
			if err != nil {
				return nil, err
			}
			fn, _ := o.(*v1.Function)
			steps[name] = fn
		}
	}
	return steps, nil
}

// MapStepFunction is the controller.MapFunc of Functions for Workflow health (ADR-0215 Decision 8): it requeues each
// App of fn's namespace with a Workflow part one of whose steps dispatches to fn.
func (r *Reconciler) MapStepFunction(ctx context.Context, obj v1.Object) []controller.Request {
	m := obj.GetObjectMeta()
	res, err := r.store.List(ctx, v1.KindApp.GVK(), store.ListOptions{Namespace: m.Namespace})
	if err != nil {
		r.log.WarnContext(ctx, "list apps of a changed step function", "namespace", string(m.Namespace), "name", string(m.Name), "error", err)
		return nil
	}
	var reqs []controller.Request
	for _, o := range res.Items {
		a, ok := o.(*v1.App)
		if !ok {
			continue
		}
		for _, e := range entries(a) {
			if e.kind != v1.KindWorkflow {
				continue
			}
			w, err := r.get(ctx, v1.KindWorkflow, m.Namespace, e.name)
			if wf, ok := w.(*v1.Workflow); err == nil && ok && slices.Contains(stepFunctions(wf), m.Name) {
				reqs = append(reqs, controller.Request{GVK: v1.KindApp.GVK(), Namespace: a.Namespace, Name: a.Name})
				break
			}
		}
	}
	return reqs
}

// MapPart is the controller.MapFunc of every section kind: it requeues each App whose controller reference or marker
// obj carries, and each App of obj's namespace with a ref entry naming obj (Decision 4).
func (r *Reconciler) MapPart(ctx context.Context, obj v1.Object) []controller.Request {
	m := obj.GetObjectMeta()
	var reqs []controller.Request
	add := func(name v1.ObjectName) {
		req := controller.Request{GVK: v1.KindApp.GVK(), Namespace: m.Namespace, Name: name}
		if !slices.Contains(reqs, req) {
			reqs = append(reqs, req)
		}
	}
	for _, ref := range m.OwnerReferences {
		if ref.Kind == v1.KindApp {
			add(ref.Name)
		}
	}
	res, err := r.store.List(ctx, v1.KindApp.GVK(), store.ListOptions{Namespace: m.Namespace})
	if err != nil {
		r.log.WarnContext(ctx, "list apps of a changed part", "namespace", string(m.Namespace), "name", string(m.Name), "error", err)
		return reqs
	}
	k := keyOf(obj)
	for _, o := range res.Items {
		if a, ok := o.(*v1.App); ok && slices.Contains(a.Refs(), k) {
			add(a.Name)
		}
	}
	return reqs
}

// MapSecret is the controller.MapFunc of Secret (ADR-0213 Decision 8): it requeues each App of the Secret's namespace
// that declares its name, so a Secret created, changed or deleted is checked at once. It reads the Secret's metadata
// only.
func (r *Reconciler) MapSecret(ctx context.Context, obj v1.Object) []controller.Request {
	m := obj.GetObjectMeta()
	res, err := r.store.List(ctx, v1.KindApp.GVK(), store.ListOptions{Namespace: m.Namespace})
	if err != nil {
		r.log.WarnContext(ctx, "list apps of a changed secret", "namespace", string(m.Namespace), "name", string(m.Name), "error", err)
		return nil
	}
	var reqs []controller.Request
	for _, o := range res.Items {
		a, ok := o.(*v1.App)
		if ok && slices.ContainsFunc(a.Spec.Secrets, func(s v1.SecretDeclaration) bool { return s.Name == m.Name }) {
			reqs = append(reqs, controller.Request{GVK: v1.KindApp.GVK(), Namespace: m.Namespace, Name: a.Name})
		}
	}
	return reqs
}
