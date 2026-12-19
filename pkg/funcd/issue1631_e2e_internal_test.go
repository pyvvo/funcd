//go:build e2e

package funcd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
)

// An App holds a settings object as an addons part, whose target is a part of the same App or an object outside it:
// the part is stored with the App's controller reference, turns Ready once its kind's Function applied it, and goes
// with the App; a target outside the App stays, and the empty list puts its engine's default back (ADR-0337 Decisions
// 3 and 5, ADR-0340 Decision 3, ADR-0341 Decisions 4 and 6, ADR-0358 Decision 2).
func TestIssue1631_AppHoldsASettingsObject(t *testing.T) {
	t.Parallel()
	for name, inApp := range map[string]bool{"target in the App": true, "target outside the App": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := startKinds(t)
			e.register(t, rauthyKinds(e.push(t, policiesSrc, settingsContract(policyCall, clientCall))))
			app, target := loginApp("default", "web-auth"), v1.ObjectName("web-auth-login")
			if !inApp {
				e.apply(t, e.dev, identityProvider("default"))
				app.Spec.Addons, target = nil, "login"
			}
			app.Spec.Addons = append(app.Spec.Addons, v1.AppAddon{Name: "web-auth-strict", AddonObjectSpec: v1.AddonObjectSpec{
				Kind: "RauthyPasswordPolicy", Config: policy("default", "", string(target), 18, 64).Spec.Config}})
			e.apply(t, e.dev, app)

			e.waitSettled(t, "web-auth-strict", v1.PhaseReady, "")
			e.waitSent(t, 18)
			got := e.waitApp(t, "default", "web-auth")
			require.Contains(t, got.Status.Children, v1.AppChild{Kind: "RauthyPasswordPolicy", Name: "web-auth-strict", State: v1.AppChildReady})
			part, ok := e.object(t, "default", "web-auth-strict")
			require.True(t, ok)
			require.Equal(t, "RauthyPasswordPolicy", part.Spec.Kind)
			c, ok := v1.ControllerOf(part.OwnerReferences)
			require.True(t, ok)
			require.Equal(t, got.UID, c.UID, "the App controls its settings part")

			require.NoError(t, e.dev.Delete(e.ctx, v1.KindApp, "default", "web-auth"))
			require.Eventually(t, func() bool {
				_, stored := e.object(t, "default", "web-auth-strict")
				_, kept := e.object(t, "default", target)
				return !stored && kept == !inApp
			}, kindWithin, 20*time.Millisecond, "the settings part goes with the App, and its target only when the App holds it")
			if inApp {
				e.stopped(t, "default", target)
			} else {
				e.waitSent(t, 14)
			}
			e.waitFunction(t, "default", target+"-rauthypasswordpolicy", false)
		})
	}
}
