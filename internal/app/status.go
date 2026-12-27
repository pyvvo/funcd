package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/controller"
)

const (
	condReady         = v1.ConditionType("Ready")
	condShapeValid    = v1.ConditionType("ShapeValid")
	condRevisionReady = v1.ConditionType("RevisionReady")
)

// The App's Paused condition (ADR-0212 Decisions 4 and 5): True SpecPaused while spec.paused is set, False Resumed
// after a resume, absent on an App never paused.
const (
	condPaused    = v1.ConditionType("Paused")
	reasonPaused  = "SpecPaused"
	reasonResumed = "Resumed"
	messagePaused = "spec.paused is set: the App writes no part until it is resumed"
)

// The App's Ready reasons (ADR-0199 Decisions 4 and 5) and the Pruning reasons (ADR-0199 Decision 6).
const (
	reasonProgressing   = "Progressing"
	reasonChildNotReady = "ChildNotReady"
	reasonNotStarted    = "NotStarted"
	reasonChildNotOwned = "ChildNotOwned"
	reasonChildInvalid  = "ChildInvalid"
	reasonRefNotFound   = "RefNotFound"
	reasonInUse         = "InUse"
	reasonRunHeld       = "RunHeld"
	reasonDeleting      = "Deleting" // a dropped engineless part held at its deletion (ADR-0345 Decision 6)
	reasonStepNotReady  = "StepNotReady"
)

// verdict is one declared entry's state: its child line, and for a Pending or NotStarted one the App's Ready
// reason it gives and the part's own message.
type verdict struct {
	child   v1.AppChild
	cause   string
	message string
}

func partName(k v1.ObjectRef) string { return fmt.Sprintf("%s/%s", k.Kind, k.Name) }

// readiness judges every declared entry in section order (Decision 5); the part a stopped pass names is Pending
// with the stop's reason, and a part waiting lists is Lagging with its reason (ADR-0357 Decision 2). steps holds the
// step Functions of the Workflow parts, by name, nil when absent. An engineless add-on object not Ready at its
// generation is Lagging with the reason its judgment gives (ADR-0357 Decision 1); once Ready, an add-on part counts
// only once it pins the record of latest, the App's latest revision (ADR-0339 Decision 4).
func readiness(a *v1.App, ents []entry, objs map[v1.ObjectRef]v1.Object, steps map[v1.ObjectName]*v1.Function, halt *stop,
	latest v1.ObjectName, waiting map[v1.ObjectRef]string) []verdict {
	out := make([]verdict, 0, len(ents))
	for _, e := range ents {
		k := e.key(a.Namespace)
		var v verdict
		switch obj := objs[k]; {
		case halt != nil && halt.part == k:
			v = pending(halt.reason, halt.reason, "")
		case waiting[k] != "":
			v = lagging(waiting[k])
		case obj == nil && e.ref:
			v = pending(reasonRefNotFound, reasonRefNotFound, "no such object in the namespace")
		case obj == nil:
			v = pending(reasonProgressing, reasonProgressing, "not written yet")
		default:
			v = judge(obj, steps)
			o, ok := obj.(*v1.AddonObject)
			switch {
			case !ok:
			case v.child.State == v1.AppChildPending && o.Status.Workload == v1.WorkloadEngineless:
				v = lagging(v.child.Reason)
			case !e.ref && v.child.State == v1.AppChildReady && o.Status.AppRevision != latest:
				v = pending(reasonProgressing, reasonProgressing, "runs the record of "+cmp.Or(string(o.Status.AppRevision), "no revision")+
					", not of "+string(latest))
			}
		}
		v.child.Kind, v.child.Name = e.shownKind(objs[k]), e.name
		out = append(out, v)
	}
	return out
}

func pending(cause, reason, message string) verdict {
	return verdict{child: v1.AppChild{State: v1.AppChildPending, Reason: reason}, cause: cause, message: message}
}

// lagging is the verdict of a part that waits for what funcd does not run (ADR-0357 Decisions 1 and 2): settled, as a
// Pruning object, so the App's Ready, its phase, the switch and the deadline leave it out.
func lagging(reason string) verdict {
	return verdict{child: v1.AppChild{State: v1.AppChildLagging, Reason: reason}}
}

// judge applies Decision 5 to an existing part: a Function by its own rule, a kind without status is Ready once it
// exists, and any other part by its Ready condition at its generation; a Workflow whose Ready passes is then judged by
// its step Functions (ADR-0215 Decision 8).
func judge(obj v1.Object, steps map[v1.ObjectName]*v1.Function) verdict {
	if fn, ok := obj.(*v1.Function); ok {
		return judgeFunction(fn)
	}
	so, ok := obj.(v1.StatusObject)
	if !ok {
		return verdict{child: v1.AppChild{State: v1.AppChildReady}}
	}
	c, ok := so.GetStatus().Conditions.Get(condReady)
	switch {
	case !ok || c.ObservedGeneration != obj.GetObjectMeta().Generation:
		return pending(reasonProgressing, reasonProgressing, "")
	case c.Status != v1.ConditionTrue:
		return pending(reasonChildNotReady, cmp.Or(c.Reason, reasonChildNotReady), c.Message)
	}
	if w, ok := obj.(*v1.Workflow); ok {
		return judgeSteps(w, steps)
	}
	return verdict{child: v1.AppChild{State: v1.AppChildReady}}
}

// judgeSteps judges each step Function of w with judgeFunction (ADR-0215 Decision 8): a NotStarted one counts as
// settled (ADR-0200), and the first missing or Pending one makes w Pending StepNotReady, naming it.
func judgeSteps(w *v1.Workflow, steps map[v1.ObjectName]*v1.Function) verdict {
	for _, name := range stepFunctions(w) {
		fn := steps[name]
		if fn == nil {
			return pending(reasonChildNotReady, reasonStepNotReady, fmt.Sprintf("Function/%s: not found", name))
		}
		if v := judgeFunction(fn); v.child.State == v1.AppChildPending {
			return pending(v.cause, reasonStepNotReady, fmt.Sprintf("Function/%s: %s", name, v.child.Reason))
		}
	}
	return verdict{child: v1.AppChild{State: v1.AppChildReady}}
}

// stepFunctions names the Functions w's steps dispatch to: an image step's materialized Function and a ref step's
// Function. A sub-workflow step is not walked: its Workflow's own Ready counts.
func stepFunctions(w *v1.Workflow) []v1.ObjectName {
	var out []v1.ObjectName
	for _, st := range w.Spec.Steps {
		switch {
		case st.Function == nil:
		case st.Function.Ref != "":
			out = append(out, st.Function.Ref)
		case st.Function.Image != "":
			out = append(out, v1.StepFunctionName(w.Name, st.Name))
		}
	}
	return out
}

// judgeFunction: a Function is Ready when its generation has served (ShapeValid True for it, ADR-0174) and its phase is
// Ready or Idle with RevisionReady True, or it is waking: Deploying with RevisionReady True (the activator writes only
// the phase) or False Progressing. It is NotStarted while RevisionReady is Unknown NotStarted for its generation; an
// idle Function reports Ready=False NoReplicas while it serves, so its Ready condition does not decide.
func judgeFunction(fn *v1.Function) verdict {
	gen, phase, conds := fn.Generation, fn.Status.Phase, fn.Status.Conditions
	rr, ok := conds.Get(condRevisionReady)
	if !ok || rr.ObservedGeneration != gen {
		return pending(reasonProgressing, reasonProgressing, "")
	}
	if rr.Status == v1.ConditionUnknown && rr.Reason == reasonNotStarted {
		return verdict{child: v1.AppChild{State: v1.AppChildNotStarted, Reason: reasonNotStarted}, cause: reasonNotStarted, message: rr.Message}
	}
	sv, _ := conds.Get(condShapeValid)
	served := sv.Status == v1.ConditionTrue && sv.ObservedGeneration == gen
	waking := rr.Status == v1.ConditionTrue || rr.Status == v1.ConditionFalse && rr.Reason == reasonProgressing
	if served && ((phase == v1.PhaseReady || phase == v1.PhaseIdle) && rr.Status == v1.ConditionTrue || phase == v1.PhaseDeploying && waking) {
		return verdict{child: v1.AppChild{State: v1.AppChildReady}}
	}
	reason, msg := rr.Reason, rr.Message
	if c, ok := conds.Get(condReady); ok && c.Status != v1.ConditionTrue {
		reason, msg = c.Reason, c.Message
	}
	cause := reasonChildNotReady
	if phase == v1.PhaseDeploying || phase == v1.PhasePending || phase == "" || reason == reasonProgressing {
		cause = reasonProgressing
	}
	return pending(cause, cmp.Or(reason, string(phase), reasonChildNotReady), msg)
}

func anyPending(vs []verdict) bool { return anyIn(vs, v1.AppChildPending) }

// anyLagging gates the post-hooks and prune (ADR-0357 Decision 4).
func anyLagging(vs []verdict) bool { return anyIn(vs, v1.AppChildLagging) }

func anyIn(vs []verdict, state v1.AppChildState) bool {
	return slices.ContainsFunc(vs, func(v verdict) bool { return v.child.State == state })
}

// lagEnded reports whether a part that stored, the App's children before the pass, lists Lagging is judged otherwise
// in vs (ADR-0357 Decision 3).
func lagEnded(stored []v1.AppChild, vs []verdict) bool {
	return slices.ContainsFunc(vs, func(v verdict) bool {
		return v.child.State != v1.AppChildLagging && slices.ContainsFunc(stored, func(c v1.AppChild) bool {
			return c.State == v1.AppChildLagging && sameLine(c, v.child.Kind, v.child.Name)
		})
	})
}

// sameLine reports whether c is the line of the part kind/name, an add-on kind compared as the store compares it.
func sameLine(c v1.AppChild, kind v1.Kind, name v1.ObjectName) bool {
	return c.Name == name && v1.SameAddonKind(string(c.Kind), string(kind))
}

// readyCondition is the App's Ready (Decision 5): False with the stop's reason; else False naming the first Pending
// part; else Unknown NotStarted naming the first NotStarted Function; else True.
func readyCondition(vs []verdict, halt *stop) v1.Condition {
	c := v1.Condition{Type: condReady, Status: v1.ConditionTrue}
	if halt != nil {
		c.Status, c.Reason, c.Message = v1.ConditionFalse, halt.reason, halt.msg()
		return c
	}
	for _, state := range []v1.AppChildState{v1.AppChildPending, v1.AppChildNotStarted} {
		for _, v := range vs {
			if v.child.State != state {
				continue
			}
			c.Status = v1.ConditionFalse
			if state == v1.AppChildNotStarted {
				c.Status = v1.ConditionUnknown
			}
			c.Reason = v.cause
			c.Message = fmt.Sprintf("%s/%s: %s", v.child.Kind, v.child.Name, v.child.Reason)
			if v.message != "" {
				c.Message += ": " + v.message
			}
			return c
		}
	}
	return c
}

// appPhase sets the App's phase and returns its Ready condition (ADR-0200 Decision 6): Deploying while the latest
// revision is Deploying or none exists; Failed while it is Failed, with Ready=False HookFailed when a pre-hook failed
// it, else ChildNotReady, and its message unless the pass stopped; once it is current, ADR-0199 Decision 5: Ready once
// no part is Pending, which records the generation in status.observedGeneration, then Degraded while a part is Pending,
// a post-hook failed (HookFailed, ranked after a stop and before a part, ADR-0214 Decision 4) or a pass stops,
// whatever the generation: a pause or a resume bumps it without a stamp (ADR-0212 Decision 7). ChildNotReady is for
// Failed and Degraded only, so a Deploying App reports Progressing instead, naming the pre-hook not done yet.
func appPhase(a *v1.App, latest *v1.AppRevision, vs []verdict, halt *stop, hp hookPass) v1.Condition {
	ready := readyCondition(vs, halt)
	switch {
	case latest != nil && latest.Status.Phase == v1.PhaseFailed:
		a.Status.Phase = v1.PhaseFailed
		if halt == nil {
			c, _ := latest.Status.Conditions.Get(condChildrenReady)
			reason := reasonChildNotReady
			if hookFailedOn(latest) {
				c, _ = latest.Status.Conditions.Get(condApplied)
				reason = reasonHookFailed
			}
			ready = v1.Condition{Type: condReady, Status: v1.ConditionFalse, Reason: reason, Message: c.Message}
		}
	case latest == nil || latest.Name != a.Status.CurrentRevision:
		a.Status.Phase = v1.PhaseDeploying
		switch {
		case halt == nil && hp.pre != nil:
			ready = v1.Condition{Type: condReady, Status: v1.ConditionFalse, Reason: reasonProgressing, Message: preHookMessage(hp.pre)}
		case ready.Reason == reasonChildNotReady:
			ready.Reason = reasonProgressing
		}
	case halt == nil && hp.post != nil && hp.post.failed:
		a.Status.Phase = v1.PhaseDegraded
		ready = v1.Condition{Type: condReady, Status: v1.ConditionFalse, Reason: reasonHookFailed, Message: hp.failure}
	case ready.Status != v1.ConditionFalse:
		a.Status.Phase, a.Status.ObservedGeneration = v1.PhaseReady, a.Generation
	default:
		a.Status.Phase = v1.PhaseDegraded
	}
	return ready
}

// publish writes the App's status, before any AppRevision status (ADR-0200 Decision 6), and reports whether it did:
// a Conflict means the App changed, and its watch brings the next pass. A stopped pass, or one that leaves a Pruning
// object, or a part that waits for a Store's key, whose write changes no object (ADR-0379 Decision 11), requeues after
// the supervision period, since what blocks it does not requeue the App; a rollout short of
// its deadline requeues at the deadline if that is earlier (left).
func (r *Reconciler) publish(ctx context.Context, a *v1.App, revs []*v1.AppRevision, vs []verdict, pruning []v1.AppChild, halt *stop,
	left time.Duration, hp hookPass) (controller.Result, bool, error) {
	var latest *v1.AppRevision
	if len(revs) > 0 {
		latest = revs[len(revs)-1]
	}
	ready := appPhase(a, latest, vs, halt, hp)
	ready.ObservedGeneration = a.Generation
	r.setCondition(&a.Status.Conditions, ready)
	a.Status.Children = make([]v1.AppChild, 0, len(vs)+len(pruning))
	for _, v := range vs {
		a.Status.Children = append(a.Status.Children, v.child)
	}
	a.Status.Children = append(a.Status.Children, pruning...)
	var res controller.Result
	if halt != nil || len(pruning) > 0 || slices.ContainsFunc(vs, func(v verdict) bool { return waitsForKey(v.child) }) {
		res.RequeueAfter = r.supervisionPeriod
	}
	if left > 0 && (res.RequeueAfter == 0 || left < res.RequeueAfter) {
		res.RequeueAfter = left
	}
	if _, err := r.store.Update(ctx, a); err != nil {
		if fault.KindOf(err) == fault.Conflict {
			return res, false, nil
		}
		return controller.Result{}, false, fault.Wrapf(err, fault.KindOf(err), op, "update app status %s/%s", a.Namespace, a.Name)
	}
	return res, true, nil
}

// setCondition is Conditions.Set with the transition time read from the injected clock, as every time this package
// reads (ADR-0200).
func (r *Reconciler) setCondition(cs *v1.Conditions, c v1.Condition) {
	old, ok := cs.Get(c.Type)
	cs.Set(c)
	if !ok || old.Status != c.Status {
		i := slices.IndexFunc(*cs, func(x v1.Condition) bool { return x.Type == c.Type })
		(*cs)[i].LastTransitionTime = v1.NewTimestamp(r.clock.Now())
	}
}
