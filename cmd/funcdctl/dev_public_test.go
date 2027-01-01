//go:build dev

package main

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/testkit/oidcprovider"
	"github.com/pyvvo/funcd/pkg/funcd"
)

const publicHost = "mac.example.test"

// scenario: dev-sign-in-behind-https (ADR-0254 Decision 4) — with dev.platform.server.edgePublicScheme: https, behind a
// proxy that terminates TLS and keeps the Host header, the edge registers and uses an https callback with the proxy's
// port in place of the gateway's, and its state cookie is Secure with the __Host- prefix.
func TestScenarioDevSignInBehindHTTPS(t *testing.T) {
	requireNode(t)
	t.Parallel()
	for name, tc := range map[string]struct{ port, callback string }{
		"proxy on 443":       {callback: "https://" + publicHost + "/.auth/callback"},
		"proxy on port 8443": {port: "      edgePublicPort: 8443\n", callback: "https://" + publicHost + ":8443/.auth/callback"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			devSignInBehindHTTPS(t, "dev:\n  platform:\n    server:\n      edgePublicScheme: https\n"+tc.port, tc.callback)
		})
	}
}

// devSignInBehindHTTPS runs dev from file and checks where its edge sends a visitor of publicHost.
func devSignInBehindHTTPS(t *testing.T, file, callback string) {
	ctx := context.Background()
	idp := oidcprovider.New(t, oidcprovider.Options{})
	files := nodeFunction("api", "", okBuild)
	files[devConfigFile] = file
	dir := devProject(t, files)
	var cfg devConfig
	_, _, err := resolveDevRun("test", dir, nil, nil, &cfg)
	require.NoError(t, err)
	cfg.platform = []funcd.Option{funcd.WithOIDCBackChannel(idp.Transport())}
	inst := startDevWith(t, dir, cfg)
	require.Equal(t, cfg.server, inst.server, "the address that the banner's hosts take")

	provider := &v1.OIDCProvider{TypeMeta: v1.TypeMeta{APIVersion: v1.KindOIDCProvider.GVK().APIVersion(), Kind: v1.KindOIDCProvider}}
	provider.Name, provider.Namespace, provider.ResourceGroup = "sso", devNamespace, "rg1"
	provider.Spec = v1.OIDCProviderSpec{Issuer: idp.Issuer(), Client: v1.OIDCProviderClient{Registration: &v1.OIDCRegistration{}}}
	route := &v1.Route{TypeMeta: v1.TypeMeta{APIVersion: v1.KindRoute.GVK().APIVersion(), Kind: v1.KindRoute}}
	route.Name, route.Namespace, route.ResourceGroup = "api", devNamespace, "rg1"
	route.Spec = v1.RouteSpec{Host: publicHost, Auth: &v1.RouteAuth{Mode: v1.AuthOIDC, Provider: "sso"},
		Rules: []v1.RouteRule{{Path: "/", Backend: v1.RouteBackend{Function: "api"}}}}
	for _, obj := range []v1.Object{provider, route} {
		_, err := inst.client.Apply(ctx, obj)
		require.NoError(t, err)
	}

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var signIn *url.URL
	var cookies []*http.Cookie
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, inst.gatewayURL+"/", nil)
		require.NoError(t, err)
		req.Host = publicHost
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		resp, err := noFollow.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		signIn, err = resp.Location()
		cookies = resp.Cookies()
		return err == nil && resp.StatusCode == http.StatusFound
	}, 20*time.Second, 50*time.Millisecond, "the edge sends a visitor to the provider")
	require.Equal(t, callback, signIn.Query().Get("redirect_uri"))
	require.Len(t, cookies, 1)
	require.Equal(t, "__Host-funcd_auth."+devNamespace+".sso", cookies[0].Name)
	require.True(t, cookies[0].Secure)
	require.Equal(t, []string{callback}, idp.Clients()[signIn.Query().Get("client_id")].RedirectURIs)
}

// The banner names a Route's or a Site's host as browsers reach it: at the gateway, or at the proxy the keys describe.
func TestDevBannerNamesThePublicAddress(t *testing.T) {
	t.Parallel()
	obj, ok := v1.NewObject(v1.KindApp)
	require.True(t, ok)
	app := obj.(*v1.App)
	app.Spec.Routes = []v1.AppRoute{
		{Name: "web", RouteSpec: v1.RouteSpec{Host: publicHost, Rules: []v1.RouteRule{{Path: "/"}}}},
		{Name: "api", RouteSpec: v1.RouteSpec{Rules: []v1.RouteRule{{Path: "/api"}}}},
	}
	for name, tc := range map[string]struct {
		server devFileServer
		want   string
	}{
		"no key":          {want: "http://mac.example.test:8795/"},
		"https":           {server: devFileServer{EdgePublicScheme: "https"}, want: "https://mac.example.test/"},
		"https on a port": {server: devFileServer{EdgePublicScheme: "https", EdgePublicPort: 8443}, want: "https://mac.example.test:8443/"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &devInstance{app: app, gatewayURL: "http://127.0.0.1:8795", server: tc.server}
			require.Equal(t, [][2]string{{"route", tc.want}, {"route", "http://127.0.0.1:8795/api"}}, d.appEndpoints())
		})
	}
}

// A change of the public address takes a restart, as every platform key does.
func TestDevPublicAddressChangeNeedsARestart(t *testing.T) {
	t.Parallel()
	var https devFileKeys
	https.Platform.Server = devFileServer{EdgePublicScheme: "https", EdgePublicPort: 8443}
	changed := changedDevKeys(devFileKeys{}, https)
	require.Equal(t, []string{"platform.server.edgePublicScheme", "platform.server.edgePublicPort"}, changed)
	for _, key := range changed {
		require.NotContains(t, devReloadKeys(), key)
	}
}
