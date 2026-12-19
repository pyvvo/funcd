# ADR-0376: An App declares its own sign-in client, which its Routes name

- **Status**: Implemented (2026-12-20), review passed with no finding
  ([report](../reviews/adr-0376-implementation-claude-opus-5-5.md)); Reviewing (2026-12-19, implemented); Accepted (2026-12-19), by the decider, relayed by the IAM Studio session after both briefs and a YAML
  walk-through of `auth.client` on a Site, a Function's address and a Namespace's `edgeDefaults`, with the four points to
  confirm as proposed (point 1: any developer of the namespace may declare a client for now); after two rounds of an
  independent judge (a subagent), the second with no Blocker or Major, and its Minors folded
- **Date**: 2026-12-19
- **Deciders**: green-0-rabbit
- **Tags**: edge, auth, oidc, apps, iam
- **Realizes**: [FEAT-0018/F281](../feat/0018-feat-addons.md) (sign-in clients an App declares)
- **Supersedes (in part)**, with back-links at acceptance:
  [ADR-0335](0335-the-edge-signs-users-in-with-an-openid-connect-provider.md) Decision 2 (the `oidc` stance takes a
  `client`: Decision 3), Decision 3 (a host's entries also use one client: Decision 3), Decisions 4 and 5 (a sign-in,
  its `aud` checks and its cookies use the host's client: Decision 4) and Decision 10 (the 503 while a provider has no
  usable client, and the conditions of a stance whose client is missing, mismatched or in conflict: Decisions 3 and 4);
  [ADR-0336](0336-funcd-registers-the-edges-sign-in-client.md) Decision 2 (the provider's client keeps the callbacks
  of the hosts that name no client, and a client's `client_name` is its `displayName`: Decision 5) and Decision 3 (a
  pass also sends the PUT when the read's `client_name` is not the wanted one: Decision 5)
- **Relates to**: [ADR-0199](0199-app-resource.md) (its open question 2, which Decision 2 answers; its open question 1
  stays open: Decision 6),
  [ADR-0337](0337-an-app-template-carries-its-add-on.md) (a section added to the App),
  [ADR-0362](0362-app-deploy-and-delete-show-their-progress-as-a-live-view.md) (the live view's rows),
  [ADR-0375](0375-funcd-generates-an-oidcproviders-session-key-when-none-is-set.md) (the provider's session key),
  [ADR-0213](0213-app-config-and-secret-declarations.md) (no Secret value in an App)

## Context & Need

An OIDCProvider has one client, which every host that names it shares, registered as `funcd <ns> <name>` (ADR-0336
Decision 2), so a provider's sign-in page shows that name for every App of the namespace. An App cannot hold its
sign-in setup either: its spec has no section for it, and ADR-0199 left sections for IAM kinds to "the ADR of the first
app that needs one". IAM Studio's Apps need a client each, under their own name and logo (the logo comes from the rauthy
add-on's `RauthyClientBranding`, pyvvo/funcd-addons#47), while which issuer the edge trusts stays the namespace's
decision, the OIDCProvider.

## Scenarios

The namespace is `staging`, with the OIDCProvider `sso` (`client.registration`, `Ready`). The App `notes` declares the
OIDCClient `notes` (provider `sso`, display name `Notes`) and the Route `notes` on `notes.example.com`, whose stance is
mode `oidc`, provider `sso` and client `notes`, unless a scenario says otherwise.

- `scenario: oidc-app-client`. *When* `notes` is deployed, *Then* funcd registers a client whose `client_name` is
  `Notes` and whose redirect URI is `https://notes.example.com/.auth/callback`; the OIDCClient `notes` turns `Ready`
  with `status.clientId`, and a browser on `notes.example.com` is sent to the provider with that client ID and signs in.
- `scenario: oidc-provider-client-unchanged`. *Given* the Route `www` on `www.example.com` naming `sso` and no client,
  *Then* it signs in with `sso`'s own client, whose callbacks hold `www.example.com` and not `notes.example.com`.
- `scenario: oidc-only-app-clients`. *Given* no host that names `sso` without a client, *Then* `sso` keeps its client
  with `ClientSynced=False`, `Unused` (or is `Pending`, `Unused` if it never registered one), and `notes` still
  registers its client and signs in.
- `scenario: oidc-client-conflict`. *Given* a second Route on `notes.example.com` naming client `other`, *Then* that
  Route is `Ready=False` with `ClientConflict`, keeps its claims and answers 503 on its paths.
- `scenario: oidc-client-missing`. *Given* a Route naming client `ghost`, *Then* it is `Ready=False` with
  `ClientNotFound` and answers 503 on its paths until `ghost` exists; one whose client names another provider is
  `ClientMismatch`.
- `scenario: oidc-app-client-deleted`. *When* `funcdctl app delete notes` runs, *Then* the OIDCClient and its Secret are
  gone; the client stays at the provider until its idle purge (ADR-0336 Scope).
- `scenario: oidc-client-display-name`. *When* the App's next revision sets `displayName: Notes 2`, *Then* the next
  pass updates the client's `client_name` at the provider.
- `scenario: oidc-client-rights`. *Then* a developer of `staging` may create an OIDCClient and a viewer gets 403, so an
  App grants nothing its author lacks (ADR-0199 Decision 9).
- `scenario: oidc-client-live-view`. *When* `funcdctl app deploy` runs, *Then* the live view shows a row
  `OIDCClient/notes` that turns ready once the client is stored.

## Scope

In: the `OIDCClient` kind, the App's `oidcClients` section, the stance's `client`, the sign-in with a host's client, the
client's registration, its rights. Out: an OIDCProvider, Policy, Role, RolesAssignment or Identity as an App part; a
client made by hand (an OIDCClient is always registered by funcd); a per-kind limit on who declares a client (Open
questions); ending the provider's session at sign-out (#1628).

## Constraints & Decision drivers

Which issuer the edge trusts stays the namespace's (the OIDCProvider). No Secret value in an App (ADR-0213). Reuse:
ADR-0336's registration and upkeep, ADR-0335's stance resolution and conflict path, the App's section rules (ADR-0199).

## Alternatives considered

| Option | Verdict |
|---|---|
| **An `OIDCClient` kind beside the provider's own client, in an App section, named by the stance** ✅ | Chosen: the trust stays on the provider; each App gets its client and name; hosts outside Apps change nothing |
| One OIDCProvider per App (works today) | Rejected as the answer: each needs its own host, is applied outside the App, repeats the App's values and stays after `app delete` |
| An OIDCProvider as an App part | Rejected: an App could make the edge trust any issuer |
| Move `client` and `sessionSecret` off the OIDCProvider | Rejected: hosts outside any App (Routes, a workload's `ingress.auth`, `edgeDefaults.auth`) would lose their client |
| Pick a host's client from the App that owns its Route | Rejected: two Apps sharing a host by path would make the choice ambiguous; a named client resolves as the provider does |
| A client's key of its own | Rejected: ADR-0335 Decision 5 seals each cookie with its client ID as additional data; the provider's key (ADR-0375) suffices |

## Decision

1. **The kind.** `OIDCClient`, namespaced: `provider` (required, an OIDCProvider of the namespace), `displayName`
   (optional, at most 100 characters), `credentialSecretName` (optional, default the client's name) and `rotate`, as
   ADR-0336 Decision 1's registration fields. Its status carries ADR-0336's `clientId`, `callbacks` and
   `observedRotate`. funcd always registers it: a client made by hand stays the provider's `credentialsSecret`.
2. **The App section** (answers ADR-0199 open question 2). `oidcClients`, whose entries declare an OIDCClient or refer
   to one with `ref`, as every section's (ADR-0199 Decision 1). The App controller writes, prunes and collects them as
   its other parts, with the owner collector's pair (App, OIDCClient). Its `credentialSecretName` names a Secret funcd
   writes, not one a part reads, so the App's `secrets` need not declare it (ADR-0213). It is the App's only IAM
   section: an OIDCProvider, Policy, Role, RolesAssignment or Identity stays the namespace's.
3. **The stance** (amends ADR-0335 Decisions 2, 3 and 10). `client` joins the stance (`RouteAuth`, `EdgeAuth`), so a
   rule, a Route, a workload's `ingress.auth` and the Namespace's `edgeDefaults.auth` may name an OIDCClient: with mode
   `oidc` only, beside the required `provider`, else 400. An entry's client resolves with its provider: the rule's, else
   the entry's, else the Namespace's. A host's entries use one client, unset included: the aggregator refuses an entry
   whose client differs from an earlier entry's there, or that uses two itself, `ClientConflict`, after
   `ProviderConflict`, and the entry keeps its claims. An entry whose client is missing is `ClientNotFound`, and one
   whose client names another provider is `ClientMismatch`. Each answers 503 on the entry's paths and sets the
   condition ADR-0335 Decision 10 sets for `ProviderNotFound` on that kind: `Ready=False` on a Route, `IngressReady=False`
   on a Function or an add-on object, `RouteNotReady` on a Site, `EdgeDefaultsReady=False` on a Namespace.
4. **The sign-in** (amends ADR-0335 Decisions 4, 5 and 10). On a host whose stance names a client, the edge signs in
   with that OIDCClient's credentials: the authorize request, the code exchange and its retry, the ID token's `aud`
   check at the callback and at each session read, and the cookies' additional data use its client ID. The cookie
   names and the provider's session key are unchanged: one client per host, and each cookie is host-only and bound to
   its client ID. On such a host, the 503 `sign-in is unavailable` follows from the client's usable credentials, the
   provider's session key and its discovery and keys, never from the provider's own client. Bearer tokens keep the
   provider's `audiences` (ADR-0335 Decision 6).
5. **The registration** (amends ADR-0336 Decisions 2 and 3). The OIDCClient's reconciler, the kind's one, runs
   ADR-0336 Decisions 2 to 4, 6 and 7 for the client, with the same code, and so its `Ready` and `ClientSynced`:
   - `redirect_uris` are the callbacks of every host whose effective stance names the client;
   - `client_name` is its `displayName`, else `funcd <ns> <name>`;
   - a registration also sends the provider's `client.registration.tokenSecret` when that is set;
   - the answer goes into its Secret, owned by the client, with ADR-0336's reasons;
   - a pass also sends the PUT when the read's `client_name` is not the wanted one, for a provider's client too; a
     read that leaves out `client_name` triggers nothing.
   The provider's own client keeps only the callbacks of the hosts that name the provider and no client. The client
   also waits, `Pending`, while its provider is missing (`ProviderNotFound`) or fails one of ADR-0335 Decision 10's
   checks other than `ClientSecretMissing` (`ProviderNotReady`, whose message names it). A provider `Pending` for its
   own client, such as `Unused` (ADR-0336 Decision 7), holds no client back. A discovery with no
   `registration_endpoint` is `RegistrationFailed`.
6. **Rights.** OIDCClient is a namespaced kind under the built-in RBAC (ADR-0018): a developer of the namespace may
   write it and a viewer may read it, so ADR-0199 Decision 9 holds for it and an App grants nothing its author lacks.
   The decider asked that a role and a Cedar Policy decide who declares a client. That is not met today: Cedar governs
   workload actions only (`kv`, `sql`, `secret`, `addon::call`; `internal/auth/routing.go` keeps the API's writes on
   RBAC), so no Policy limits it, and ADR-0199 open question 1 stays open.
7. **The live view** (ADR-0362). An OIDCClient part has its row as every part: waiting with its reason until it is
   `Ready`, then ready.

## Design model

None. The registration is ADR-0336's mechanism for a second kind, which
[`docs/design/oidc/client-rotation.fizz`](../design/oidc/client-rotation.fizz) models unchanged. The host-to-client
rule is one function that both the aggregator and the registration's callbacks read, so the two agree by construction;
the Decision adds no timer, race, reservation or conditional write.

## Behavior rows

- **security.md**: "An OIDCClient registers its client" and its upkeep rows, as the provider's (Decision 5); deleting
  an App's OIDCClient (Decision 2); the provider's upkeep row gains the `client_name` trigger (Decision 5).
- **calls.md**: the row "An `oidc` Route whose provider is missing or conflicts" gains `ClientNotFound`,
  `ClientMismatch` and `ClientConflict` (Decision 3).
- **apps.md**: the `oidcClients` section (Decision 2).

## Temporary workarounds

None.

## Contracts

```go
// api/types/v1alpha1/oidcclient.go (new).
type OIDCClient struct {
	TypeMeta   `json:",inline"`
	ObjectMeta `json:"metadata"`
	Spec       OIDCClientSpec   `json:"spec"`
	Status     OIDCClientStatus `json:"status,omitempty"`
}

type OIDCClientSpec struct {
	Provider             ObjectName `json:"provider" doc:"The OIDCProvider of the namespace at which funcd registers the client."`
	DisplayName          string     `json:"displayName,omitempty" maxLength:"100" doc:"The name the provider shows for the client, sent as client_name; unset, funcd <namespace> <name>."`
	CredentialSecretName ObjectName `json:"credentialSecretName,omitempty" doc:"The Secret funcd writes the client to, as the provider's registration does; unset, the client's name."`
	Rotate               int64      `json:"rotate,omitempty" minimum:"0" doc:"Raise it above status.observedRotate to rotate the client's secret."`
}

type OIDCClientStatus struct {
	Status         `json:",inline"`
	ClientID       string   `json:"clientId,omitempty"`
	Callbacks      []string `json:"callbacks,omitempty"`
	ObservedRotate int64    `json:"observedRotate,omitempty"`
}

// RouteAuth and EdgeAuth gain, beside Provider:
Client ObjectName `json:"client,omitempty" doc:"With mode oidc, an OIDCClient of the provider that the host signs in with; unset, the provider's own client. Refused with another mode."`

// AppSpec gains a section, entries shaped as AppRoute's:
OIDCClients []AppOIDCClient `json:"oidcClients,omitempty" doc:"The OIDCClients that the App declares or refers to; no two entries name the same one."`

type AppOIDCClient struct {
	Name           ObjectName `json:"name,omitempty"`
	Ref            ObjectName `json:"ref,omitempty"`
	OIDCClientSpec `json:",inline"`
}
```

```yaml
# An App template's part and its Route.
oidcClients:
  - name: ${{ app.name }}
    provider: sso
    displayName: Notes
routes:
  - name: ${{ app.name }}
    host: notes.example.com
    auth:
      mode: oidc
      provider: sso
      client: ${{ app.name }}
```

| Consumes | Exposes |
|---|---|
| the OIDCProvider's discovery and `client.registration.tokenSecret`; the stances of Routes, workloads and the Namespace | the kind and its routes, RBAC like every namespaced kind; its Secret, owned; the reasons `ClientConflict`, `ClientNotFound`, `ClientMismatch` (Routes) and `ProviderNotReady` (clients); `ProviderNotFound` and ADR-0336's on the client |

## Implementation plan

- `api/types/v1alpha1`: `oidcclient.go` with its validation, `client` in `RouteAuth`/`EdgeAuth`, the App section; the
  generated docs and schema (`just gen`).
- Every site a new kind threads through: the kind registry, the store, the API routes, RBAC, the SDK and `funcdctl get`,
  the owner collector's pairs (App, OIDCClient) and (OIDCClient, Secret), whose App pair makes it a section kind
  (`sectionKinds`, `internal/app`), backup scope, the live view's rows.
- `internal/edge/oidc`: the OIDCClient reconciler over `register.go`'s code, and the host's client in the sign-in,
  callback and session code; `internal/edge/router/aggregator.go`: `ClientConflict`; the router: `ClientNotFound` and
  `ClientMismatch` as 503.
- Docs: the sign-in guide's section "An App's own client", the App spec page, an example App with `oidcClients`, and the
  behavior rows above.
- **Tests**: one per Scenario, `TestScenarioOidcAppClient`, `...ProviderClientUnchanged`, `...OnlyAppClients`,
  `...ClientConflict`, `...ClientMissing`, `...AppClientDeleted`, `...ClientDisplayName`, `...ClientRights`,
  `...ClientLiveView`, beside ADR-0335's and ADR-0336's, with their harness's fake provider; unit tests of the
  stance's validation and resolution.
- **Done when**: every scenario test passes under `-race`, the guide's example App signs in with its own client against
  rauthy under `funcdctl dev`, and `scripts/agent/gate.sh` and CI are green.

## Review checklist

- [ ] An OIDCClient is registered with the callbacks of exactly the hosts that name it, under its `displayName`, and
      a changed `displayName` reaches the provider at the next pass.
- [ ] The provider's own client no longer lists a host that names an OIDCClient; a host that names none is unchanged.
- [ ] `client` is refused without mode `oidc`; a host's entries use one client, `ClientConflict` otherwise.
- [ ] A missing or mismatched client gives `ClientNotFound` or `ClientMismatch` and 503, never the provider's client.
- [ ] The sign-in, the exchange, the `aud` check and the cookies use the host's client ID.
- [ ] `app delete` removes the OIDCClient and its Secret; a viewer cannot write one.
- [ ] Each Scenario has its named, passing test; the behavior rows are in.

## Consequences

**Positive**: each App gets its own client, shown under its name, and carries it in its template; the trust stays on
the namespace's provider; hosts outside Apps change nothing. **Negative (accepted)**: a deleted client stays at the
provider until its idle purge, as a provider's does (ADR-0336); a host has one client, so two Apps that share a host
share a client.

## Open questions

- **A per-kind limit on who declares a client**: the built-in RBAC has no per-kind roles, and Cedar Policies govern
  workload actions only, so it waits for the IAM work that adds per-kind roles (ADR-0199 open question 1).
- **Ending the provider's session at sign-out, per client**: #1628.

## References

- [ADR-0199](0199-app-resource.md) Decisions 1, 6, 7 and 9, open questions 1 and 2; ADR-0335 Decisions 2 to 6 and 10;
  ADR-0336 Decisions 1 to 7; ADR-0362; ADR-0375; ADR-0018 (the built-in RBAC).
- Feature issue: https://github.com/pyvvo/funcd/issues/1630. Decided with the decider on 2026-12-19.
