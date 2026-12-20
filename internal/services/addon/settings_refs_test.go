package addon_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/services/addon"
)

// scenario: settings-ref-sent — a kind whose refs name spec.config.client sends, with each object, the client ID of the
// OIDCClient it names (ADR-0341 Decision 2, amended 2026-12-20). A name that finds no client sends no ref, and the
// target's pass comes back within refPoll; the client ID, once it shows, brings a call that carries it.
func TestScenarioSettingsRefSent(t *testing.T) {
	t.Parallel()
	g := newImageRig(t)
	g.editAddon(func(at *v1.AddonAttributes) {
		at.Settings[0].Refs = []v1.AddonRef{{Field: "spec.config.client", Kind: v1.KindOIDCClient}}
	})
	g.policy("strict", "login", 16)
	o := g.object("strict")
	o.Spec.Config = json.RawMessage(`{"provider":"login","lengthMin":16,"client":"notes"}`)
	_, err := g.st.Update(g.ctx, o)
	require.NoError(t, err)
	g.applied("strict")
	require.Empty(t, g.lastCall().call.Objects[0].Refs, "no OIDCClient notes yet")
	res := g.pass("login")
	require.Positive(t, res.RequeueAfter)
	require.LessOrEqual(t, res.RequeueAfter, addon.RefPoll, "the pass looks again for the client")

	c := &v1.OIDCClient{TypeMeta: v1.TypeMeta{APIVersion: "funcd.io/v1alpha1", Kind: v1.KindOIDCClient}}
	c.Name, c.Namespace, c.ResourceGroup = "notes", "default", "rg1"
	c.Spec.Provider, c.Spec.DisplayName = "sso", "Notes"
	_, err = g.st.Create(g.ctx, c)
	require.NoError(t, err)
	g.pass("login")
	g.noCall("a client with no client ID sends no ref, so nothing changed")

	got, err := g.st.Get(g.ctx, v1.KindOIDCClient.GVK(), "default", "notes")
	require.NoError(t, err)
	c = got.(*v1.OIDCClient)
	c.Status.ClientID = "dyn$notes"
	_, err = g.st.Update(g.ctx, c)
	require.NoError(t, err)
	g.pass("login")
	g.callEnds("login")
	call := g.lastCall().call
	require.Equal(t, "change", call.Cause)
	require.Equal(t, map[string]addon.SettingsRef{"client": {ClientID: "dyn$notes"}}, call.Objects[0].Refs)
	body, err := json.Marshal(call.Objects[0])
	require.NoError(t, err)
	require.Contains(t, string(body), `"refs":{"client":{"clientId":"dyn$notes"}}`)
}

// A kind with no refs sends none: its calls keep the shape its Function's contract checks.
func TestSettingsWithoutRefsSendNone(t *testing.T) {
	t.Parallel()
	g := newImageRig(t)
	g.policy("strict", "login", 16)
	g.applied("strict")
	body, err := json.Marshal(g.lastCall().call.Objects[0])
	require.NoError(t, err)
	require.NotContains(t, string(body), `"refs"`)
}
