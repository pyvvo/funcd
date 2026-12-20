package oidc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/pyvvo/funcd/api/fault"
	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
	"github.com/pyvvo/funcd/internal/ownedstore"
	"github.com/pyvvo/funcd/internal/store"
)

// The keys of the Secrets an OIDCProvider reads and writes (ADR-0335 Decision 1, ADR-0336 Decisions 1 and 2).
const (
	keySessionKey        = "SESSION_KEY"
	keyClientID          = "CLIENT_ID"
	keyClientSecret      = "CLIENT_SECRET"
	keyRegistrationToken = "REGISTRATION_ACCESS_TOKEN"
	keyRegistrationURI   = "REGISTRATION_CLIENT_URI"
	keyTokenSecret       = "REGISTRATION_TOKEN"
)

// sessionKeyBytes is SESSION_KEY's length, AES-256's key (ADR-0335 Decision 5).
const sessionKeyBytes = 32

// The reasons of ADR-0335 Decision 10, in the order the reconciler checks them.
const (
	ReasonSessionSecretMissing = "SessionSecretMissing"
	ReasonSessionKeyInvalid    = "SessionKeyInvalid"
	ReasonClientSecretMissing  = "ClientSecretMissing"
	ReasonAddonBehindProvider  = "AddonBehindProvider"
	ReasonDiscoveryFailed      = "DiscoveryFailed"
	ReasonIssuerMismatch       = "IssuerMismatch"
)

// AddonObject is what the sign-in reads of an add-on object (ADR-0332): its name, its engine's own address
// (status.address, "" while it has none) and its edge address (spec.ingress).
type AddonObject struct {
	Name    v1.ObjectName
	Address string
	Ingress *v1.Ingress
}

// Addons reads a namespace's add-on objects; the platform binds it to the stored AddonObject kind (ADR-0332). Get is
// a fault.NotFound when ns holds no object of that name.
type Addons interface {
	Get(ctx context.Context, ns v1.NamespaceName, name v1.ObjectName) (AddonObject, error)
	List(ctx context.Context, ns v1.NamespaceName) ([]AddonObject, error)
}

// noAddons is the Addons of a platform without add-on objects.
type noAddons struct{}

func (noAddons) Get(_ context.Context, ns v1.NamespaceName, name v1.ObjectName) (AddonObject, error) {
	return AddonObject{}, fault.NotFoundf("oidc.Addons", "add-on object %s/%s not found", ns, name)
}
func (noAddons) List(context.Context, v1.NamespaceName) ([]AddonObject, error) { return nil, nil }

// discovery is what the gate and the reconciler read of a provider's discovery document (OpenID Connect Discovery 1.0
// §3).
type discovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	RegistrationEndpoint  string `json:"registration_endpoint"`
	EndSessionEndpoint    string `json:"end_session_endpoint"`
	// BackchannelLogoutSupported says the provider sends logout tokens (Back-Channel Logout 1.0 §2.1, ADR-0377).
	BackchannelLogoutSupported bool     `json:"backchannel_logout_supported"`
	SigningAlgs                []string `json:"id_token_signing_alg_values_supported"`
	AuthMethods                []string `json:"token_endpoint_auth_methods_supported"`
}

// checkError is a failed check of ADR-0335 Decision 10: its reason and a message that names no Secret value.
type checkError struct {
	reason  string
	message string
}

func (e *checkError) Error() string { return e.reason + ": " + e.message }

// discover reads issuer's discovery document over c, at the engine's own address when address is set, and checks it
// (ADR-0335 Decisions 4 and 7): its issuer is issuer, and it names the endpoints the sign-in uses, https ones without
// an engine, and an asymmetric signing algorithm.
func discover(ctx context.Context, c *http.Client, issuer, address string) (discovery, *checkError) {
	u, err := rebase(strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", address)
	if err != nil {
		return discovery{}, &checkError{ReasonDiscoveryFailed, err.Error()}
	}
	body, err := get(ctx, c, u)
	if err != nil {
		return discovery{}, &checkError{ReasonDiscoveryFailed, err.Error()}
	}
	var d discovery
	if err := json.Unmarshal(body, &d); err != nil {
		return discovery{}, &checkError{ReasonDiscoveryFailed, fmt.Sprintf("the discovery document at %s is not JSON", u)}
	}
	if d.Issuer != issuer {
		return discovery{}, &checkError{ReasonIssuerMismatch, fmt.Sprintf("the discovery document names the issuer %q, not %q", d.Issuer, issuer)}
	}
	if d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" || d.JWKSURI == "" {
		return discovery{}, &checkError{ReasonDiscoveryFailed, "the discovery document names no authorization_endpoint, token_endpoint or jwks_uri"}
	}
	if address == "" {
		for _, e := range []string{d.TokenEndpoint, d.JWKSURI, d.RegistrationEndpoint} {
			if e != "" && !strings.HasPrefix(e, "https://") {
				return discovery{}, &checkError{ReasonDiscoveryFailed, fmt.Sprintf("the discovery document names %s, which is not https", e)}
			}
		}
	}
	if len(d.algs()) == 0 {
		return discovery{}, &checkError{ReasonDiscoveryFailed, "the discovery document lists no RS, PS, ES or EdDSA signing algorithm"}
	}
	return d, nil
}

// algs are the asymmetric algorithms discovery lists (ADR-0335 Decision 4).
func (d discovery) algs() []string {
	var out []string
	for _, a := range asymmetricAlgs() {
		if slices.Contains(d.SigningAlgs, string(a)) {
			out = append(out, string(a))
		}
	}
	return out
}

// authMethod is client_secret_post when discovery lists it, else client_secret_basic (ADR-0335 Decision 4).
func (d discovery) authMethod() string {
	if slices.Contains(d.AuthMethods, methodPost) {
		return methodPost
	}
	return methodBasic
}

const (
	methodPost  = "client_secret_post"
	methodBasic = "client_secret_basic"
)

// source is what a pass or a call reads of one provider from the store: the provider, its Secrets and its add-on
// object. A missing Secret is nil.
type source struct {
	provider *v1.OIDCProvider
	session  *v1.Secret
	client   *v1.Secret
	addon    *AddonObject
}

// read reads the provider ns/name and what it names; a missing provider is a fault.NotFound.
func read(ctx context.Context, st store.Store, addons Addons, ns v1.NamespaceName, name v1.ObjectName) (*source, error) {
	const op = "oidc.read"
	obj, err := st.Get(ctx, v1.KindOIDCProvider.GVK(), ns, name)
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "get OIDCProvider %s/%s", ns, name)
	}
	p, ok := obj.(*v1.OIDCProvider)
	if !ok {
		return nil, fault.Internalf(op, "object %s/%s is not an OIDCProvider", ns, name)
	}
	s := &source{provider: p}
	if s.session, err = secret(ctx, st, ns, p.SessionSecretName()); err != nil {
		return nil, err
	}
	if s.client, err = secret(ctx, st, ns, p.ClientSecretName()); err != nil {
		return nil, err
	}
	if p.Spec.Addon != "" {
		switch a, err := addons.Get(ctx, ns, p.Spec.Addon); {
		case err == nil:
			s.addon = &a
		case fault.KindOf(err) != fault.NotFound:
			return nil, fault.Wrapf(err, fault.KindOf(err), op, "get add-on object %s/%s", ns, p.Spec.Addon)
		}
	}
	return s, nil
}

// secret is the Secret ns/name, nil when it does not exist.
func secret(ctx context.Context, st store.Store, ns v1.NamespaceName, name v1.ObjectName) (*v1.Secret, error) {
	if name == "" {
		return nil, nil
	}
	obj, err := st.Get(ctx, v1.KindSecret.GVK(), ns, name)
	switch {
	case fault.KindOf(err) == fault.NotFound:
		return nil, nil
	case err != nil:
		return nil, fault.Wrapf(err, fault.KindOf(err), "oidc.secret", "get Secret %s/%s", ns, name)
	}
	sec, ok := obj.(*v1.Secret)
	if !ok {
		return nil, fault.Internalf("oidc.secret", "object %s/%s is not a Secret", ns, name)
	}
	return sec, nil
}

// check runs ADR-0335 Decision 10's checks before discovery, in its order, for a sign-in with client, "" for the
// provider's own: the session Secret and key, a credentialsSecret's keys, which no OIDCClient reads (ADR-0376 Decisions
// 4 and 5), and an add-on object behind the provider. It returns the session key. With spec.sessionSecret unset, the
// generated Secret counts only with the provider's marker (ADR-0375 Decision 10).
func (s *source) check(client v1.ObjectName) ([]byte, *checkError) {
	p := s.provider
	name, generated := p.SessionSecretName(), p.Spec.SessionSecret == ""
	if s.session == nil {
		if generated {
			return nil, &checkError{ReasonSessionSecretMissing, fmt.Sprintf("the Secret %q that funcd generates for the provider does not exist yet", name)}
		}
		return nil, &checkError{ReasonSessionSecretMissing, fmt.Sprintf("the Secret %q of spec.sessionSecret does not exist", name)}
	}
	if generated && !ownedstore.Marked(s.session.OwnerReferences, p) {
		return nil, &checkError{ReasonSecretNotOwned, fmt.Sprintf("the Secret %q exists and funcd did not write it for this provider; it is left alone", name)}
	}
	key, ok := s.session.Spec.Data[keySessionKey]
	if !ok && !generated {
		return nil, &checkError{ReasonSessionSecretMissing, fmt.Sprintf("the Secret %q holds no %s", name, keySessionKey)}
	}
	if len(key) != sessionKeyBytes {
		return nil, &checkError{ReasonSessionKeyInvalid, fmt.Sprintf("%s of the Secret %q holds %d bytes, not %d", keySessionKey, name, len(key), sessionKeyBytes)}
	}
	if client == "" && p.Spec.Client.Registration == nil && (s.client == nil || len(s.client.Spec.Data[keyClientID]) == 0 ||
		len(s.client.Spec.Data[keyClientSecret]) == 0) {
		return nil, &checkError{ReasonClientSecretMissing, fmt.Sprintf("the Secret %q of spec.client.credentialsSecret does not hold %s and %s", p.Spec.Client.CredentialsSecret, keyClientID, keyClientSecret)}
	}
	if a := s.addon; a != nil {
		if provider, _, ok := a.Ingress.Stance().OIDC(); ok && provider == p.Name {
			return nil, &checkError{ReasonAddonBehindProvider, fmt.Sprintf("the add-on object %q that serves the provider signs its own callers in with it", a.Name)}
		}
	}
	return key, nil
}

// address is the engine's own address the provider is reached at, "" without spec.addon; an add-on object that is
// missing or has no address yet is DiscoveryFailed.
func (s *source) address() (string, *checkError) {
	p := s.provider
	if p.Spec.Addon == "" {
		return "", nil
	}
	if s.addon == nil {
		return "", &checkError{ReasonDiscoveryFailed, fmt.Sprintf("spec.addon %q names no add-on object of namespace %s", p.Spec.Addon, p.Namespace)}
	}
	if s.addon.Address == "" {
		return "", &checkError{ReasonDiscoveryFailed, fmt.Sprintf("the add-on object %q has no engine address yet", p.Spec.Addon)}
	}
	return s.addon.Address, nil
}

// ownClient is the registered client the Secret holds, when the Secret is the provider's own (ADR-0336 Decision 2).
func (s *source) ownClient() (*v1.Secret, bool) {
	if s.client == nil || !ownedstore.Marked(s.client.OwnerReferences, s.provider) {
		return nil, false
	}
	return s.client, true
}

// credentials are the client ID and secret the sign-in uses, empty when the Secret holds none or, under
// registration, is not the provider's own.
func (s *source) credentials() (id, secret string) {
	sec := s.client
	if s.provider.Spec.Client.Registration != nil {
		own, ok := s.ownClient()
		if !ok {
			return "", ""
		}
		sec = own
	}
	if sec == nil {
		return "", ""
	}
	return string(sec.Spec.Data[keyClientID]), string(sec.Spec.Data[keyClientSecret])
}

// clientSource is an OIDCClient of a provider and its Secret, nil when missing (ADR-0376 Decisions 4 and 5).
type clientSource struct {
	client *v1.OIDCClient
	secret *v1.Secret
}

// readClient reads the OIDCClient name of p's namespace and its Secret; a client that is missing, or another provider's,
// is an error.
func readClient(ctx context.Context, st store.Store, p *v1.OIDCProvider, name v1.ObjectName) (*clientSource, error) {
	const op = "oidc.readClient"
	obj, err := st.Get(ctx, v1.KindOIDCClient.GVK(), p.Namespace, name)
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), op, "get OIDCClient %s/%s", p.Namespace, name)
	}
	c, ok := obj.(*v1.OIDCClient)
	if !ok {
		return nil, fault.Internalf(op, "object %s/%s is not an OIDCClient", p.Namespace, name)
	}
	if c.Spec.Provider != p.Name {
		return nil, fault.Invalidf(op, "the OIDCClient %s/%s is a client of the OIDCProvider %q, not of %q", p.Namespace, name, c.Spec.Provider, p.Name)
	}
	return clientOf(ctx, st, c)
}

// clientsOf are the OIDCClients of p's namespace whose provider is p, in name order.
func clientsOf(ctx context.Context, st store.Store, p *v1.OIDCProvider) ([]*clientSource, error) {
	list, err := st.List(ctx, v1.KindOIDCClient.GVK(), store.ListOptions{Namespace: p.Namespace})
	if err != nil {
		return nil, fault.Wrapf(err, fault.KindOf(err), "oidc.clientsOf", "list the OIDCClients of %s", p.Namespace)
	}
	var out []*clientSource
	for _, o := range list.Items {
		c, ok := o.(*v1.OIDCClient)
		if !ok || c.Spec.Provider != p.Name {
			continue
		}
		cs, err := clientOf(ctx, st, c)
		if err != nil {
			return nil, err
		}
		out = append(out, cs)
	}
	return out, nil
}

func clientOf(ctx context.Context, st store.Store, c *v1.OIDCClient) (*clientSource, error) {
	sec, err := secret(ctx, st, c.Namespace, c.ClientSecretName())
	if err != nil {
		return nil, err
	}
	return &clientSource{client: c, secret: sec}, nil
}

// credentials are the client's ID and secret, empty unless its Secret is the client's own (ADR-0376 Decision 5).
func (c *clientSource) credentials() (id, secret string) {
	if c.secret == nil || !ownedstore.Marked(c.secret.OwnerReferences, c.client) {
		return "", ""
	}
	return string(c.secret.Spec.Data[keyClientID]), string(c.secret.Spec.Data[keyClientSecret])
}
