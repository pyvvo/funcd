package v1alpha1

import (
	"cmp"
	"unicode/utf8"

	"github.com/pyvvo/funcd/api/fault"
)

// maxOIDCClientDisplayName is the longest spec.displayName an OIDCClient takes (ADR-0376 Decision 1).
const maxOIDCClientDisplayName = 100

// OIDCClient is a sign-in client that funcd registers at an OIDCProvider of its namespace, for the hosts whose stance
// names it (ADR-0376, FEAT-0018 F281): an App declares its own, shown under the App's name.
type OIDCClient struct {
	TypeMeta   `json:",inline"`
	ObjectMeta `json:"metadata"`
	Spec       OIDCClientSpec   `json:"spec"`
	Status     OIDCClientStatus `json:"status,omitempty"`
}

// OIDCClientSpec names the provider and the registration's fields (ADR-0376 Decision 1).
type OIDCClientSpec struct {
	Provider             ObjectName `json:"provider" doc:"The OIDCProvider of the namespace at which funcd registers the client."`
	DisplayName          string     `json:"displayName,omitempty" maxLength:"100" doc:"The name the provider shows for the client, sent as client_name; unset, funcd <namespace> <name>."`
	CredentialSecretName ObjectName `json:"credentialSecretName,omitempty" doc:"The Secret funcd writes the client to, as the provider's registration does; unset, the client's name."`
	Rotate               int64      `json:"rotate,omitempty" minimum:"0" doc:"Raise it above status.observedRotate to rotate the client's secret."`
}

// OIDCClientStatus is the shared Status with the client funcd keeps, as an OIDCProvider's (ADR-0336 Contracts).
type OIDCClientStatus struct {
	Status         `json:",inline"`
	ClientID       string   `json:"clientId,omitempty" doc:"The client ID the stored client carries."`
	Callbacks      []string `json:"callbacks,omitempty" doc:"The callbacks funcd last applied to the registered client's redirect URIs, sorted."`
	ObservedRotate int64    `json:"observedRotate,omitempty" doc:"The spec.rotate value funcd last applied: a rotation is done once it equals rotate."`
}

// GroupVersionKind returns the constant GVK for OIDCClient.
func (c *OIDCClient) GroupVersionKind() GroupVersionKind { return KindOIDCClient.GVK() }

// GetStatus returns the shared Status pointer, implementing StatusObject.
func (c *OIDCClient) GetStatus() *Status { return &c.Status.Status }

// ClientSecretName is the Secret that holds the client: credentialSecretName, else the client's name.
func (c *OIDCClient) ClientSecretName() ObjectName {
	return cmp.Or(c.Spec.CredentialSecretName, c.Name)
}

// Validate checks the envelope and the spec's shape. That the provider exists and registers the client is the
// reconciler's (ADR-0376 Decision 5).
func (c *OIDCClient) Validate() error {
	const op = "OIDCClient.Validate"
	if err := validateMeta(c.TypeMeta, &c.ObjectMeta, KindOIDCClient); err != nil {
		return err
	}
	if c.Spec.Provider == "" {
		return fault.Invalidf(op, "spec.provider is required")
	}
	fields := []string{"spec.provider", "spec.credentialSecretName"}
	for i, n := range []ObjectName{c.Spec.Provider, c.Spec.CredentialSecretName} {
		if n != "" && !dnsLabel.MatchString(string(n)) {
			return fault.Invalidf(op, "%s %q is not a valid DNS-1123 label", fields[i], n)
		}
	}
	if n := utf8.RuneCountInString(c.Spec.DisplayName); n > maxOIDCClientDisplayName {
		return fault.Invalidf(op, "spec.displayName holds %d characters, more than %d", n, maxOIDCClientDisplayName)
	}
	if c.Spec.Rotate < 0 {
		return fault.Invalidf(op, "spec.rotate %d must not be negative", c.Spec.Rotate)
	}
	return nil
}
