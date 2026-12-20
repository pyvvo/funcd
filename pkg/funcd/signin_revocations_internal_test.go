package funcd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/activator"
	"github.com/pyvvo/funcd/internal/eventing"
	"github.com/pyvvo/funcd/internal/sensor"
	"github.com/pyvvo/funcd/internal/store"
	"github.com/pyvvo/funcd/internal/store/memory"
)

// fixedUpstream is a Function's ready worker at one URL.
type fixedUpstream string

func (u fixedUpstream) Upstream(context.Context, activator.FunctionRef) (string, bool, error) {
	return string(u), true, nil
}

// The revocations Function gets a CloudEvent of the call's type, source and data, and its spec.timeout bounds the call
// (ADR-0377 Decision 6).
func TestSignInRevocationsCallsTheFunction(t *testing.T) {
	t.Parallel()
	got := make(chan eventing.CloudEvent, 2)
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev eventing.CloudEvent
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &ev)
		got <- ev
		if ev.Type == "funcd.oidc.revocation.keep" {
			select {
			case <-stall:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = w.Write([]byte(`{"records":[],"next":""}`))
	}))
	t.Cleanup(worker.Close)
	st := store.New(memory.New())
	obj, ok := v1.NewObject(v1.KindFunction)
	require.True(t, ok)
	fn := obj.(*v1.Function)
	fn.Name, fn.Namespace, fn.ResourceGroup = "signin-revocations", "staging", "rg1"
	fn.Spec.Timeout = v1.Duration(200 * time.Millisecond)
	_, err := st.Create(context.Background(), fn)
	require.NoError(t, err)
	s := signInRevocations{inv: &sensor.HTTPInvoker{Endpoints: fixedUpstream(worker.URL)}, store: st, timeout: time.Minute}

	body, err := s.Call(context.Background(), "staging", "signin-revocations", "funcd.oidc.revocation.list",
		"funcd://staging/oidcprovider/sso", []byte(`{"after":""}`), 1<<20)
	require.NoError(t, err)
	require.JSONEq(t, `{"records":[],"next":""}`, string(body))
	ev := <-got
	require.Equal(t, "funcd.oidc.revocation.list", ev.Type)
	require.Equal(t, "funcd://staging/oidcprovider/sso", ev.Source)
	require.JSONEq(t, `{"after":""}`, string(ev.Data))

	start := time.Now()
	_, err = s.Call(context.Background(), "staging", "signin-revocations", "funcd.oidc.revocation.keep",
		"funcd://staging/oidcprovider/sso", []byte(`{"sid":"s","expiresAt":"2026-12-21T10:00:00Z"}`), 0)
	require.Error(t, err, "a Function that answers past its spec.timeout fails the call")
	require.Less(t, time.Since(start), 10*time.Second, "bounded by the Function's 200ms, not the default")
}
