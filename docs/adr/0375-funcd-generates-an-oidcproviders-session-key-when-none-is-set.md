# ADR-0375: funcd generates an OIDCProvider's session key when none is set

- **Status**: Implemented (2026-12-19), review passed with one Minor placed here ([report](../reviews/adr-0375-implementation-claude-opus-5-5.md)); Accepted (2026-12-19), by the decider, relayed by the IAM Studio session after both briefs and a YAML
  walk-through, with the three points to confirm as proposed; after two rounds of an independent judge (a subagent),
  the second with no Blocker or Major, and its Minors folded
- **Date**: 2026-12-19
- **Deciders**: green-0-rabbit
- **Tags**: edge, auth, oidc, secrets
- **Realizes**: [FEAT-0018/F280](../feat/0018-feat-addons.md) (session keys funcd generates)
- **Supersedes (in part)**, with back-links at acceptance:
  [ADR-0335](0335-the-edge-signs-users-in-with-an-openid-connect-provider.md) Decision 1, its `sessionSecret` clause,
  and Decision 10, its first checks (`SessionSecretMissing`, `SessionKeyInvalid`)
- **Relates to**: [ADR-0336](0336-funcd-registers-the-edges-sign-in-client.md) (Decision 2's owned Secret, reused),
  [ADR-0213](0213-app-config-and-secret-declarations.md) (no Secret value in an App),
  ADR-0376 (an App's sign-in client, accepted the same day)

## Context & Need

An OIDCProvider seals its sign-in cookies with `SESSION_KEY`, 32 random bytes in the Secret that `sessionSecret`
names, and the field is required (ADR-0335 Decision 1). Someone makes that key by hand, and until they do the provider is
`Ready=False` with `SessionSecretMissing` and every host that names it answers 503 (ADR-0335 Decision 10). An App cannot
ship the key, since an App holds no Secret value (ADR-0213), so a deploy alone never gives a working sign-in. funcd
already writes and owns a provider's client credentials (ADR-0336 Decision 2); the key can be written the same way.

## Scenarios

The namespace is `staging`, with the OIDCProvider `sso` and the Route `app` on `app.example.com` naming it, as in
ADR-0335's scenarios.

- `scenario: oidc-session-key-generated`. *Given* `sso` with no `sessionSecret`, *When* it is applied, *Then* funcd
  writes the Secret `sso-session`, owned by `sso`, whose `SESSION_KEY` holds 32 random bytes, and a sign-in on
  `app.example.com` ends with a session cookie that the next call opens.
- `scenario: oidc-session-key-kept`. *When* funcd restarts, or a pass runs again, *Then* `sso-session` keeps its key and
  a session made before stays valid.
- `scenario: oidc-session-key-not-owned`. *Given* a Secret `sso-session` that funcd did not write for `sso`, even one
  holding a valid key, *Then* `sso` is `Ready=False` with `SecretNotOwned` naming it, the Secret is left alone, `app`
  answers 503, and no cookie is sealed with that key.
- `scenario: oidc-session-key-renewed`. *When* someone deletes `sso-session`, *Then* the next pass writes a new key and
  every session of `sso` ends.
- `scenario: oidc-session-key-set`. *Given* `sessionSecret: keys`, *Then* `sso` uses `keys` as ADR-0335 says, with
  `SessionSecretMissing` and `SessionKeyInvalid`, and writes no Secret.
- `scenario: oidc-session-key-collected`. *When* `sso` is deleted, *Then* the owner collector removes `sso-session`.

## Scope

Unchanged ([ADR-0335](0335-the-edge-signs-users-in-with-an-openid-connect-provider.md)). In: the optional field, the
generated Secret, its readiness reasons. Out: a rotation counter for the generated key (deleting it renews it).

## Constraints & Decision drivers

Unchanged ([ADR-0335](0335-the-edge-signs-users-in-with-an-openid-connect-provider.md)), plus: reuse ADR-0336's owned
Secret and its reasons rather than add a mechanism.

## Alternatives considered

| Option | Verdict |
|---|---|
| **Optional field, funcd generates the key into a Secret it owns** ✅ | Chosen: no hand-made key; an App that relies on a provider needs nothing more; a set field works as today |
| Keep `sessionSecret` required | Rejected: every provider needs a hand-made key, and no App can ship one |
| A key per client (ADR-0376's `OIDCClient`) | Rejected: ADR-0335 Decision 5 already seals each cookie with its client ID as additional data, so a key per client adds no isolation |
| Put `SESSION_KEY` into the client Secret of ADR-0336 | Rejected: that Secret exists only with `client.registration`, and a provider with `credentialsSecret` would still need a hand-made key |
| A `rotate` counter for the generated key, as the client's | Rejected for now: deleting the Secret renews the key, which is what a counter would do |

## Decision

Numbered as the parts of ADR-0335 they replace; item 11 is new.

1. **The `sessionSecret` clause** (replaces ADR-0335 Decision 1's). `sessionSecret` is optional. The provider's key is
   read from `SessionSecretName()`: `spec.sessionSecret`, else `<provider>-session`, shortened with a hash past 63
   characters as an AddonRevision's name (`revisionLabel`), as `ClientSecretName()` defaults the client's Secret. The
   reconciler and the edge read that one Secret; with the field unset, they use it only when it carries the provider's
   marker (`internal/ownedstore`, the current-UID marker ADR-0336 Decision 2 uses for the client Secret).
10. **The first checks** (replace ADR-0335 Decision 10's `SessionSecretMissing` and `SessionKeyInvalid`). With
    `sessionSecret` set, they are ADR-0335's. Unset, they are, in order: `SecretNotOwned`, a Secret of the generated
    name without the provider's marker, left alone; `SecretIssueFailed`, a failed write; then `SessionKeyInvalid`, an
    owned Secret with no `SESSION_KEY` or a key that is not 32 bytes. While the generated Secret is absent, before its
    first create or after a deletion, the edge answers 503 and `Ready` shows `SessionSecretMissing` naming it, until
    the next pass creates it. ADR-0336 Decision 7 uses the first two reasons for the client Secret; the message names
    the session Secret. The edge answers 503 while any of them holds, so a foreign Secret's key never seals a cookie.
    ADR-0335 Decision 10's later checks follow unchanged. The generated name can equal another provider's client
    Secret (provider `sso-session` keeps its client in `sso-session` by default), which fails closed with
    `SecretNotOwned` on one of them.
11. **One key, kept** (new). The reconciler creates the generated Secret only after a read returned NotFound, with 32
    bytes from `crypto/rand` and the provider's marker and controller reference (`ownedstore.Refs(p, DeletionDelete)`,
    as for the client Secret); it never writes over an existing Secret, so a key survives passes, restarts and
    Restores (a Secret is backed up as stored, ADR-0204 Decision 3). A deleted Secret is created again with a new key
    at the next pass, which ends every session of the provider; deleting an invalid one renews it the same way. The
    owner collector's pair (OIDCProvider, Secret) collects it with the provider. When `sessionSecret` is set later,
    the generated Secret stays until the provider goes, so unsetting the field again restores the old sessions' key.

## Design model

None. The Secret is created only when absent, by one writer, and read by every pass and every sign-in; no timer holds
it, and a lost create is made again by the next pass. ADR-0336's
[`docs/design/oidc/client-rotation.fizz`](../design/oidc/client-rotation.fizz) is unchanged.

## Behavior rows

- **security.md**: the row "An OIDCProvider that cannot serve" gains `SecretNotOwned` and `SecretIssueFailed` for the
  generated key; a new row "An OIDCProvider without `sessionSecret`" (Decisions 1 and 11), with its renewal on deletion.

## Temporary workarounds

None.

## Contracts

```go
// api/types/v1alpha1/oidc.go: the field becomes optional.
type OIDCProviderSpec struct {
	// ...
	SessionSecret ObjectName `json:"sessionSecret,omitempty" doc:"A Secret of the namespace whose SESSION_KEY holds 32 random bytes, the key that seals the sign-in cookies; unset, funcd generates the key into a Secret it owns, <name>-session. A new key ends every session of the provider."`
}

// SessionSecretName is the Secret whose SESSION_KEY seals the provider's cookies: spec.sessionSecret, else
// <provider>-session, shortened with a hash of the provider's name when that would pass 63 characters.
func (p *OIDCProvider) SessionSecretName() ObjectName
```

| Consumes | Exposes |
|---|---|
| the provider's spec; the Secret `SessionSecretName()`; `crypto/rand` | that Secret, created and owned when the field is unset; the reasons `SecretNotOwned` and `SecretIssueFailed` on `Ready` |

## Implementation plan

- `api/types/v1alpha1/oidc.go`: `omitempty`, `SessionSecretName()`; validation drops the required check; the generated
  docs follow (`just gen`, the spec pages).
- `internal/edge/oidc/provider.go`: `read` loads `SessionSecretName()`, and `check` runs Decision 10's first checks,
  with the marker required when the field is unset; `reconcile.go`: before the checks, a NotFound read of the
  generated Secret creates it with `ownedstore.Refs`, never `Ensure` over an existing one.
- `docs/behavior/security.md` (above), the sign-in guide and spec pages, and the example
  `api/types/v1alpha1/examples/sign-in/oidcprovider.yaml`, which drops its `sessionSecret`.
- **Tests**: one per Scenario, `TestScenarioOidcSessionKey<Name>`, beside ADR-0335's in `internal/edge/oidc`, the
  collected Secret through `TestPairsCoverEveryControllerRef`; unit tests of the name and of each reason.
- **Done when**: the six scenario tests pass under `-race`, the guide's example signs in with no hand-made key, and
  `scripts/agent/gate.sh` and CI are green.

## Review checklist

- [ ] With `sessionSecret` unset, the generated Secret holds 32 random bytes under `SESSION_KEY`, owned by the provider.
- [ ] The Secret is created only after a NotFound read; no pass, restart or Restore replaces an existing key.
- [ ] A Secret of the generated name without the provider's marker gives `SecretNotOwned`, is never written, and seals
      no cookie.
- [ ] A set `sessionSecret` behaves exactly as ADR-0335 Decisions 1 and 10 say.
- [ ] Each Scenario has its named, passing test; `docs/behavior/security.md` holds the rows above.

## Consequences

**Positive**: a provider signs users in with no hand-made key; an App's sign-in works after one deploy once its
namespace has a provider; the key never leaves funcd. **Negative (accepted)**: deleting the generated Secret ends every
session; the key is backed up like every Secret, so whoever restores a backup holds it. **Risk**: none new: the key had
the same exposure in a hand-made Secret.

## Open questions

None.

## References

- [ADR-0335](0335-the-edge-signs-users-in-with-an-openid-connect-provider.md) Decisions 1, 5 and 10;
  [ADR-0336](0336-funcd-registers-the-edges-sign-in-client.md) Decisions 2 and 7; ADR-0213; ADR-0204 Decision 3;
  ADR-0178 (the current-UID marker).
- Feature issue: https://github.com/pyvvo/funcd/issues/1629. Decided with the decider on 2026-12-19.
