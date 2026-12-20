package funcd

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"time"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/eventing"
	"github.com/pyvvo/funcd/internal/sensor"
	"github.com/pyvvo/funcd/internal/store"
)

// signInRevocations calls an OIDCProvider's revocations Function through an invoker of the hooks' kind, within the
// Function's spec.timeout, else invoke.defaultTimeout (ADR-0377 Decision 6).
type signInRevocations struct {
	inv     *sensor.HTTPInvoker
	store   store.Store
	timeout time.Duration
}

func (s signInRevocations) Call(ctx context.Context, ns v1.NamespaceName, fn v1.ObjectName, eventType, source string, data []byte, limit int64) ([]byte, error) {
	timeout := cmp.Or(s.timeout, v1.DefaultInvokeTimeout)
	if obj, err := s.store.Get(ctx, v1.KindFunction.GVK(), ns, fn); err == nil {
		if f, ok := obj.(*v1.Function); ok && f.Spec.Timeout > 0 {
			timeout = time.Duration(f.Spec.Timeout)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	now := time.Now()
	ev := eventing.CloudEvent{SpecVersion: "1.0", ID: fmt.Sprintf("revocation-%d", now.UnixNano()), Source: source,
		Type: eventType, Time: v1.NewTimestamp(now), DataContentType: "application/json", Data: data}
	return s.inv.InvokeReply(ctx, ns, fn, ev, limit)
}

// engineEdge is the base URL an add-on engine reaches the edge at, where a provider sends its logout tokens: the edge on
// the bridge address where the egress gateway runs (ADR-0353 Decisions 1 and 2), else none, since an engine then reaches
// nothing outward (ADR-0352 Decision 2) or, under funcdctl dev, has no route to funcd's listeners (ADR-0377 Decision 5).
func (p *Platform) engineEdge() string {
	bridge, ok := p.bridgeEdge()
	if !ok {
		return ""
	}
	_, port, err := net.SplitHostPort(p.dataPlaneAddr)
	if err != nil {
		return ""
	}
	scheme := "http"
	if p.cfg.tlsSpec != nil {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(bridge.String(), port)
}
