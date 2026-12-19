package function

import (
	"context"
	"errors"
	"fmt"
	"slices"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/controller"
	"github.com/pyvvo/funcd/internal/edge/router"
	"github.com/pyvvo/funcd/internal/route/owned"
	"github.com/pyvvo/funcd/internal/store"
)

// condIngressReady reports the Route a Function owns for an address of its own (ADR-0241 Decision 5), as a
// Lake reports its edge entry.
const condIngressReady v1.ConditionType = "IngressReady"

// syncRoute writes the Route of a Function whose ingress names a host or a path, deletes it when that address goes,
// and sets IngressReady from it, or to ProviderNotFound, ClientNotFound or ClientMismatch while its oidc stance cannot
// sign callers in (ADR-0335 Decision 10, ADR-0376 Decision 3). It reports whether the condition changed, so the pass
// writes the status.
func (r *Reconciler) syncRoute(ctx context.Context, fn *v1.Function) (bool, error) {
	name := owned.FunctionRouteName(fn.Name)
	prev, had := fn.Status.Conditions.Get(condIngressReady)
	ing := fn.Spec.Ingress
	refused, message, err := router.StanceRefusal(ctx, r.store, fn.Namespace, fn.Spec.Ingress.Stance(), "spec.ingress.auth")
	if err != nil {
		return false, err
	}
	if ing == nil || ing.Host == "" && ing.Path == "" {
		if err := owned.Remove(ctx, r.store, fn, name); err != nil {
			return false, err
		}
		fn.Status.Conditions = slices.DeleteFunc(fn.Status.Conditions, func(c v1.Condition) bool { return c.Type == condIngressReady })
		if refused != "" {
			fn.Status.Conditions.Set(stanceRefused(fn, refused, message))
			cur, _ := fn.Status.Conditions.Get(condIngressReady)
			return !had || prev != cur, nil
		}
		return had, nil
	}
	spec := v1.RouteSpec{Host: ing.Host, Enabled: ing.Enabled, Rules: []v1.RouteRule{{
		Path:    v1.IngressPath(ing, v1.KindFunction, fn.Name),
		Backend: v1.RouteBackend{Function: fn.Name},
	}}}
	if ing.Auth != nil {
		auth := *ing.Auth
		spec.Auth = &auth
	}
	cond := v1.Condition{Type: condIngressReady, Status: v1.ConditionTrue, Reason: "Programmed"}
	rt, err := owned.Ensure(ctx, r.store, fn, name, spec)
	switch {
	case errors.Is(err, owned.ErrNotOwned):
		cond = v1.Condition{Type: condIngressReady, Status: v1.ConditionFalse, Reason: "RouteNotOwned",
			Message: fmt.Sprintf("route %q exists and is not controlled by this function", name)}
	case err != nil:
		return false, err
	default:
		switch c, ok := rt.Status.Conditions.Get(condReady); {
		case !ok || c.ObservedGeneration < rt.Generation:
			cond = v1.Condition{Type: condIngressReady, Status: v1.ConditionFalse, Reason: "RouteNotReady",
				Message: fmt.Sprintf("route %q is pending", name)}
		case c.Reason == "Disabled":
			cond.Reason = "Disabled" // off by choice (ADR-0241 Decision 6)
		case c.Status != v1.ConditionTrue:
			cond = v1.Condition{Type: condIngressReady, Status: v1.ConditionFalse, Reason: "RouteNotReady",
				Message: fmt.Sprintf("route %q: %s: %s", name, c.Reason, c.Message)}
		}
	}
	cond.ObservedGeneration = fn.Generation
	if refused != "" && cond.Reason != "RouteNotOwned" {
		cond = stanceRefused(fn, refused, message)
	}
	fn.Status.Conditions.Set(cond)
	cur, _ := fn.Status.Conditions.Get(condIngressReady)
	return !had || prev != cur, nil
}

// stanceRefused is IngressReady while fn's own oidc stance cannot sign callers in: reason is ProviderNotFound,
// ClientNotFound or ClientMismatch (ADR-0335 Decision 10, ADR-0376 Decision 3).
func stanceRefused(fn *v1.Function, reason, message string) v1.Condition {
	return v1.Condition{Type: condIngressReady, Status: v1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: fn.Generation}
}

// MapOIDCProvider maps an OIDCProvider event to the Functions of its namespace whose ingress.auth names it, so their
// IngressReady follows it.
func (r *Reconciler) MapOIDCProvider(ctx context.Context, obj v1.Object) []controller.Request {
	return r.mapStances(ctx, obj, func(a *v1.RouteAuth, name v1.ObjectName) bool {
		provider, _, ok := a.OIDC()
		return ok && provider == name
	})
}

// MapOIDCClient maps an OIDCClient event to the Functions of its namespace whose ingress.auth names it, so their
// IngressReady follows it (ADR-0376 Decision 3).
func (r *Reconciler) MapOIDCClient(ctx context.Context, obj v1.Object) []controller.Request {
	return r.mapStances(ctx, obj, func(a *v1.RouteAuth, name v1.ObjectName) bool {
		_, _, ok := a.OIDC()
		return ok && a.Client == name
	})
}

// mapStances maps an event of an object to the Functions of its namespace whose ingress.auth names it.
func (r *Reconciler) mapStances(ctx context.Context, obj v1.Object, names func(a *v1.RouteAuth, name v1.ObjectName) bool) []controller.Request {
	meta := obj.GetObjectMeta()
	res, err := r.store.List(ctx, v1.KindFunction.GVK(), store.ListOptions{Namespace: meta.Namespace})
	if err != nil {
		r.logger.Warn("could not list the Functions a sign-in change affects", "namespace", meta.Namespace, "kind",
			obj.GroupVersionKind().Kind, "name", meta.Name, "err", err)
		return nil
	}
	var out []controller.Request
	for _, o := range res.Items {
		if fn, ok := o.(*v1.Function); ok && names(fn.Spec.Ingress.Stance(), meta.Name) {
			out = append(out, controller.Request{GVK: v1.KindFunction.GVK(), Namespace: fn.Namespace, Name: fn.Name})
		}
	}
	return out
}
