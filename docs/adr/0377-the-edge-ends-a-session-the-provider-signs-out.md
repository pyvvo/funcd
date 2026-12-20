# ADR-0377: The edge ends a session that the provider signs out (Back-Channel Logout)

- **Status**: Implemented (2026-12-20), review passed with no finding, and its lane case passed on containerd
  (`addon-rauthy-backchannel` in pyvvo/funcd-addons; [report](../reviews/adr-0377-implementation-claude-opus-5-5.md));
  Reviewing (2026-12-20, implemented); Accepted (2026-12-20), by the decider after the brief, with its three choices as proposed: fail closed
  while a read-back fails, records kept 24 h, and egress on for an add-on provider on containerd; not judged by an
  independent judge, at the decider's word of no subagent; Proposed (2026-12-20)
- **Date**: 2026-12-20
- **Deciders**: green-0-rabbit
- **Tags**: edge, auth, oidc, logout, add-ons
- **Realizes**: [FEAT-0018/F282](../feat/0018-feat-addons.md) (back-channel logout)
- **Supersedes (in part)**, with back-links at acceptance:
  [ADR-0335](0335-the-edge-signs-users-in-with-an-openid-connect-provider.md) Decision 1 (the kind gains
  `revocationsFunction`: Decision 6), Decision 5 (a session read also checks the revocations: Decision 4) and
  Decision 10 (the 503 also while a provider's kept revocations are not read back, and the reason
  `RevocationsFunctionNotFound`: Decisions 6 and 7);
  [ADR-0336](0336-funcd-registers-the-edges-sign-in-client.md) Decision 2 (the registration also sends the back-channel
  logout fields: Decision 5) and Decision 3 (a read whose back-channel logout URI differs from the wanted one triggers
  the PUT: Decision 5);
  [ADR-0353](0353-the-edge-serves-a-workload-only-its-own-namespaces-hosts.md) Decision 4 (under `/.auth/`, a
  back-channel logout resolves to the providers of the caller's namespace: Decision 3)
- **Relates to**: [ADR-0341](0341-a-function-applies-a-targets-settings.md) (the invoker funcd calls a Function
  with), [ADR-0376](0376-an-app-declares-its-own-sign-in-client.md) (an App's clients),
  [ADR-0352](0352-an-egresspolicy-names-an-add-on-object-whose-engine-it-lets-out.md) (an engine's egress), #1628 (the App's own
  sign-out ends the provider's session)

## Context & Need

An edge session is a sealed cookie that holds the ID token, valid until the token's `exp`, with no refresh and no state
on the server (ADR-0335 Decision 5). It ends there, or when the App that holds it calls `/.auth/logout` (#1628). A
sign-out elsewhere leaves it alive: in another App on the same provider (each App has its own client, ADR-0376), on the
provider's own account page, or by an admin who revokes the user's sessions. OpenID Connect Back-Channel Logout 1.0 is
the standard answer: the provider posts a signed logout token that names the session (`sid`) or the user (`sub`) to
each client's `backchannel_logout_uri`. rauthy sends one to each client that has a URI, and retries a failed delivery
every 60 to 90 s, 100 times. The edge receives none today.

The decider chose on 2026-12-20: the edge verifies and applies the tokens, the gate checks a revocation index in the
edge's memory with no control-plane call on the request path, and the records survive a restart through a Function
that the OIDCProvider names. ADR-0335 Decision 7's "back channel" is another thing: the gate's own calls to the
provider.

## Scenarios

The namespace is `staging`, on containerd with `server.network.egress: true`. It has the rauthy add-on object `login`
and the OIDCProvider `sso` (`addon: login`, `client.registration`, `revocationsFunction: signin-revocations`, `Ready`).
The Apps `notes` and `tasks` each declare an OIDCClient of `sso` and a Route on `notes.example.com` and
`tasks.example.com`. A user is signed in on both hosts, unless a scenario says otherwise.

- `scenario: bcl-other-app-signed-out`. *When* the user signs out on `notes.example.com` (`/.auth/logout`), *Then*
  rauthy sends `tasks`'s client a logout token, and the next page load on `tasks.example.com` is sent to the provider,
  which asks for credentials.
- `scenario: bcl-provider-logout`. *When* the user logs out on rauthy's account page, *Then* the next request on either
  host is not signed in.
- `scenario: bcl-subject-logout`. *Given* a logout token with `sub` and no `sid`, *Then* each session of that user at
  that client whose ID token was issued at or before the token's `iat` is signed out, and a later sign-in is not.
- `scenario: bcl-kept-across-restart`. *Given* a session signed out by a logout token, *When* funcd restarts, *Then* the
  first request on `tasks.example.com` waits for the read-back and is not signed in.
- `scenario: bcl-keep-fails`. *Given* `signin-revocations` fails, *When* a logout token arrives, *Then* the edge answers
  503 and the session is signed out at once; rauthy's next delivery, once the Function answers, gets 200.
- `scenario: bcl-read-back-fails`. *Given* `signin-revocations` fails after a restart, *Then* a request on a host of
  `sso` gets 503, and the first request after the Function answers again is served.
- `scenario: bcl-memory-only`. *Given* no `revocationsFunction`, *Then* a revocation holds until funcd stops; after a
  restart, the session is served again until its ID token's `exp`.
- `scenario: bcl-token-refused`. *Given* a logout token with a bad signature, another issuer or audience, no
  back-channel logout event, a `nonce`, neither `sid` nor `sub`, or an `iat` older than 2 minutes, *Then* the edge
  answers 400 and revokes nothing.
- `scenario: bcl-engine-pinned`. *Given* an add-on engine of the namespace `other`, *When* it posts a valid logout token
  of `sso` to the edge on the bridge address, *Then* it gets 403 and nothing is revoked.
- `scenario: bcl-registration`. *Given* discovery says `backchannel_logout_supported`, *When* funcd registers `sso`'s
  client or an OIDCClient, *Then* the client carries `backchannel_logout_uri` and
  `backchannel_logout_session_required: true`; a client registered before gets them at its next pass, and a changed
  URI (a new port after a start) is sent again.

## Scope

In: the delivery endpoint and the token's checks, the revocation index and the gate's check, the registration fields,
the revocations Function's contract and the read-back. Out: revoking Bearer tokens (ADR-0335 Decision 6: the
provider's own tokens, which introspection would decide); front-channel logout; the revocations Function itself (the
rauthy add-on ships one, in pyvvo/funcd-addons); a delivery forwarded between nodes (Open questions); a client made by
hand (`credentialsSecret`), whose URI the admin sets at the provider.

## Constraints & Decision drivers

No control-plane call on the request path (the decider, 2026-12-20). No new store: each of the four Badger instances
belongs to one service (the metastore, workflow run state, the event store, KV). One verifier for rauthy and outside
providers: the gate already checks the provider's tokens with its keys (ADR-0335 Decision 7). Reuse: the invoker that
calls a Function from funcd (ADR-0341 Decision 2), ADR-0353's bridge listener and pin, ADR-0336's client upkeep, and
ADR-0335 Decision 10's 503.

## Alternatives considered

| Option | Verdict |
|---|---|
| **The edge verifies, a memory index, records kept by a Function that the provider names** ✅ | Chosen: no call on the request path; the record's store is the namespace's choice; one verifier |
| Records in the control-plane store | Rejected: each node would read or watch the control plane for the request path's answer |
| A fifth Badger instance in the edge | Rejected: one store per service, with its own backup and restore class to decide |
| Memory only | Rejected as the only mode: a restart serves revoked sessions until their `exp`, up to 24 h with rauthy's longest token; kept as the mode with no Function |
| An add-on Function that writes into the edge through a facet | Rejected: a privileged API into the edge, and a second verifier once outside providers come |
| A shorter ID token lifetime | Rejected: minutes of window, and each expiry sends the user through the provider (no refresh, ADR-0335 Decision 5) |
| Serve while the records are read back | Rejected: a restart's first moments would serve revoked sessions (the model's `serve-before-read`) |

## Decision

1. **The endpoint.** The edge serves `POST /.auth/backchannel-logout` on every host, as it serves `/.auth/logout`
   (ADR-0335 Decision 3), and on the bridge listener (ADR-0353 Decision 1). The body is the form field
   `logout_token`, at most 64 KiB (`maxLogoutBodyBytes`). The edge answers 200 once the revocation is applied and, with
   a revocations Function, kept; 400 with `{"error": "invalid_request"}` for a token that fails Decision 2; 403 for a
   bridge caller outside its namespace (Decision 3); 503 when the keep fails. Every answer carries
   `Cache-Control: no-store`.
2. **The token.** The candidates are the providers whose `issuer` is the token's `iss` and that have a client in its
   `aud`: their own (registered, or `credentialsSecret`'s `CLIENT_ID`) or an OIDCClient of theirs. The signature is
   checked with each candidate's keys as the gate fetches them (ADR-0335 Decision 7). The token must carry a `jti`, an
   `iat` at most 2 minutes old (`logoutTokenMaxAge`, the spec's advice) and not in the future beyond the same bound, an
   `events` member with `http://schemas.openid.net/event/backchannel-logout`, a `sid` or a `sub`, and no `nonce`; an
   `exp`, if present, must hold. The edge keeps no `jti`: a replay applies a revocation already applied.
3. **Who may deliver.** A delivery on a public listener is checked against every namespace's providers. On the bridge
   listener, it is checked only against the providers of the caller's namespace (ADR-0353 Decisions 3 and 4); a token
   whose `iss` and `aud` match only another namespace's provider gets 403 before any check of its signature.
4. **The index.** The edge keeps, per provider, in memory, the revoked `sid`s and, per `sub`, a cutoff: the latest
   logout token's `iat`. Each entry lives until its `expiresAt`, the delivery's time plus `revocationRetention`
   (24 h; rauthy's longest client token lifetime is 86400 s). A session read (ADR-0335 Decision 5) whose ID token's
   `sid` is revoked, or whose `iat` is at or before its `sub`'s cutoff, finds no session: the request goes on as signed
   out, as with an expired token. A lookup is a map read; nothing on the request path calls out. An entry past its
   `expiresAt` counts for nothing and is dropped when a delivery or a read-back next touches its provider.
5. **The registration.** When discovery has `backchannel_logout_supported: true`, the metadata of a client funcd
   registers (ADR-0336 Decision 2, and an OIDCClient's, ADR-0376) gains `backchannel_logout_uri` and
   `backchannel_logout_session_required: true`. With `addon`, the URI is the edge's bridge listener,
   `<scheme>://<bridge address>:<port>/.auth/backchannel-logout`, which the engine reaches (ADR-0353 Decision 2); under
   the process driver and `funcdctl dev`'s runtimes (ADR-0334), the data plane's address as its engines reach it; on
   containerd with egress off, where the engine reaches nothing (ADR-0352 Decision 2), no URI is sent. Without `addon`, it is the first callback host's origin (ADR-0335
   Decision 9) followed by `/.auth/backchannel-logout`. ADR-0336 Decision 3's pass also sends the PUT when the read's
   `backchannel_logout_uri` differs from the wanted one, so a new port after a start, or a removed host, reaches the
   provider at the next pass.
6. **The revocations Function.** `spec.revocationsFunction` (new, optional) names a Function of the provider's
   namespace. The edge calls it through the invoker the hooks use (ADR-0341 Decision 2), as the new caller
   `invoke.SignInRevocations`, within the Function's `spec.timeout`; an http Function fails the call (ADR-0243
   Decision 5). Each call is a CloudEvent with source `funcd://<namespace>/oidcprovider/<name>`:
   - `funcd.oidc.revocation.keep`, whose data is one record; any 2xx keeps it. Only then does the delivery get 200; a
     failed keep gets 503, and the provider's next delivery keeps it again (a record is keyed by its `sid` or `sub`).
   - `funcd.oidc.revocation.list`, whose data is `{"after": "<cursor>"}`, answered with
     `{"records": [...], "next": "<cursor>"}`, at most 1 MiB a page (`maxInvokeBytes`); the edge asks again while
     `next` is not empty.

   The Function keeps the records as it likes; a KV binding with a time limit per key is the intended store. While the
   named Function is missing, the provider's reconciler sets `Ready=False` with `RevocationsFunctionNotFound`, after
   ADR-0335 Decision 10's reasons.
7. **The read-back.** After a start, or a change of `revocationsFunction`, the first session read of the provider waits
   while the edge lists the records and merges them into the index: of two entries for one `sid`, or two cutoffs for
   one `sub`, the later one wins, and nothing applied meanwhile is dropped. One read-back runs at a time per provider
   and serves every waiting request, as one key fetch serves every waiting call (ADR-0335 Decision 7). A failed
   read-back answers the waiting requests 503 through ADR-0335 Decision 10's path, logging its cause once; the next
   session read starts another, at most one a second (`readBackRetry`). Deliveries are applied and kept meanwhile.
   Without `revocationsFunction` the index starts empty and ready.
8. **One process.** The index lives in the process that serves the hosts, which today serves them all. On
   feat/multi-node, ADR-0368 and ADR-0369 (Proposed) put a namespace and a host on one node, so a provider's deliveries
   and its hosts meet in one edge. Per-workload placement would need each delivery forwarded to the other nodes that
   serve the provider's hosts, decided with it (Open questions).

## Design model

- **Spec**: [`docs/design/oidc/backchannel-logout.fizz`](../design/oidc/backchannel-logout.fizz) · state machine
  [`backchannel-logout.md`](../design/oidc/backchannel-logout.md)
- **Assertions**:

  | Assertion | Kind | Protects | Oracle test |
  |---|---|---|---|
  | `NoAcknowledgedRevocationServed` | always | `scenario: bcl-kept-across-restart`, `scenario: bcl-read-back-fails` | `TestScenarioBclKeptAcrossRestart` |
  | `ARecordOutlivesItsToken` | always | Decision 4's retention | `TestRevocationOutlivesTheLongestToken` |
  | `ALogoutTakesEffect` | always eventually | `scenario: bcl-keep-fails` | `TestScenarioBclKeepFails` |

- **Bounds**: one logout, one crash, 8 actions. At 7 every mutant still fails, but the bound cuts the spec's own runs
  before the logout takes effect, and its liveness fails.
- **Faults**: one crash at any step, which loses the index and a delivery in flight; crash on yield off (every action
  is atomic).
- **Environment**: the provider delivers again until it gets 200 (rauthy's retries); the Function answers every call,
  so a failed keep is a crash before the answer; one shared clock.
- **Mutants**: `ack-before-keep` (200 before the keep), `no-refill` (no read-back), `refill-replaces` (the read-back
  replaces the index, the race the first draft of the spec found) and `serve-before-read` (Decision 7's wait) fail
  `NoAcknowledgedRevocationServed`; `short-retention` fails `ARecordOutlivesItsToken`.
- **Result**: pass, 236 states, 0.3 s, FizzBee v0.5.4; wider (two crashes, 10 actions): pass, 468 states.
- **Left to tests**: the token's checks (`scenario: bcl-token-refused`); that rauthy's retries reach a changed URI
  and carry a fresh token (the rauthy add-on's e2e, pyvvo/funcd-addons); the bridge pin
  (`scenario: bcl-engine-pinned`, on containerd).

## Behavior rows

- **security.md**: "A back-channel logout ends the session it names" (Decisions 1 to 4); "The revocations Function keeps
  them, read back before the first session read" (Decisions 6 and 7); the registration row gains the two fields
  (Decision 5). The chapter is near its size limit: the rows may need a chapter of their own.
- **calls.md**: the row of ADR-0335 Decision 10's 503 gains the read-back (Decision 7).

## Temporary workarounds

None.

## Contracts

```yaml
apiVersion: funcd.io/v1alpha1
kind: OIDCProvider
metadata:
  name: sso
  namespace: staging
spec:
  issuer: https://login.example.com/auth/v1/
  addon: login
  client:
    registration: {}
  sessionSecret: sso-session
  revocationsFunction: signin-revocations
```

```go
// api/types/v1alpha1/oidc.go: OIDCProviderSpec gains (new):
RevocationsFunction ObjectName `json:"revocationsFunction,omitempty" doc:"A Function of the namespace that keeps the provider's back-channel logouts, so a restart keeps them: the edge sends it each one and reads them back at its start. Empty, a restart forgets them."`

// internal/edge/oidc/revocation.go (new).

// Revocation is one record: one session, or every session of a subject signed in at or before Before.
type Revocation struct {
	SID       string    `json:"sid,omitempty"`
	Sub       string    `json:"sub,omitempty"`
	Before    time.Time `json:"before,omitzero"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// RevocationStore keeps a provider's records beyond the process: the revocations Function's driver.
type RevocationStore interface {
	Keep(ctx context.Context, ns v1.NamespaceName, provider v1.ObjectName, r Revocation) error
	List(ctx context.Context, ns v1.NamespaceName, provider v1.ObjectName, after string) ([]Revocation, string, error)
}
```

The CloudEvents' data:

```json
{"sid": "8f2c41d9", "sub": "a1b2c3", "expiresAt": "2026-12-21T10:00:00Z"}
{"after": ""}
{"records": [{"sub": "a1b2c3", "before": "2026-12-20T10:00:00Z", "expiresAt": "2026-12-21T10:00:00Z"}], "next": ""}
```

| Consumes | Exposes |
|---|---|
| Logout tokens (`POST /.auth/backchannel-logout`) | `POST /.auth/backchannel-logout` on every host and the bridge listener |
| The provider's keys (ADR-0335 Decision 7) | `backchannel_logout_uri`, `backchannel_logout_session_required` in the client's metadata |
| The revocations Function (`invoke.SignInRevocations`) | `spec.revocationsFunction`; the reason `RevocationsFunctionNotFound` |
| | Named values: `maxLogoutBodyBytes` 64 KiB, `logoutTokenMaxAge` 2 min, `revocationRetention` 24 h, `readBackRetry` 1 s |

## Implementation plan

- `api/types/v1alpha1/oidc.go`: the field, its validation (a Function name), the generated docs and schema
  (`just gen`).
- `internal/edge/oidc`: `revocation.go` (the index, the merge, the read-back, the store port and its driver over the
  invoker), `logout_token.go` (the endpoint and Decision 2's checks), the check in `sealedSession`'s callers,
  `register.go` and `reconcile.go` (Decision 5's fields and PUT trigger), `RevocationsFunctionNotFound` in the
  provider's reconciler; `internal/invoke`: the caller `SignInRevocations`; the bridge pin's resolution of
  `/.auth/backchannel-logout` (ADR-0353 Decision 4's code).
- `internal/testkit/oidcprovider`: `backchannel_logout_supported`, the client's two fields, and a helper that signs a
  logout token with the provider's key.
- Docs: the sign-in guide's "End a session" gains back-channel logout and `revocationsFunction`; the OIDCProvider spec
  page; the behavior rows above.
- **Tests**: one per Scenario, `TestScenarioBclOtherAppSignedOut`, `...ProviderLogout`, `...SubjectLogout`,
  `...KeptAcrossRestart`, `...KeepFails`, `...ReadBackFails`, `...MemoryOnly`, `...TokenRefused`, `...EnginePinned`
  (on containerd, the Linux tests), `...Registration`, with the fake provider; unit tests of the checks, the merge and
  `TestRevocationOutlivesTheLongestToken`; the oracle markers of the Design model.
- **Done when**: every scenario test passes under `-race`; `just check-specs` passes; the rauthy add-on's two-Apps e2e
  passes against a build of this branch; `scripts/agent/gate.sh` and CI are green.

## Review checklist

- [ ] A token is applied only after Decision 2's checks against a candidate provider; each failure gets 400 and
      revokes nothing.
- [ ] A bridge caller is checked only against its namespace's providers, and gets 403 otherwise.
- [ ] A revoked `sid`, or an ID token issued at or before its `sub`'s cutoff, finds no session; nothing on the request
      path calls the control plane or the Function, except the one read-back after a start.
- [ ] The delivery gets 200 only after the keep; a failed keep gets 503 and leaves the revocation applied.
- [ ] The read-back merges, never replaces; the first session read waits for it, and a failed one gives 503.
- [ ] The registration carries the two fields when discovery supports them, with the URI of Decision 5, and a changed
      URI triggers the PUT.
- [ ] Each Scenario and assertion has its named, passing test; the behavior rows are in.

## Consequences

**Positive**: a sign-out anywhere at the provider ends the edge's sessions within one delivery; the request path reads
one map; outside providers work as rauthy does; the namespace chooses where its records live. **Negative
(accepted)**: a session whose ID token lives longer than 24 h outlives its revocation by the difference (rauthy caps
tokens at 24 h); without a Function, a restart forgets; with one, sign-in on the provider's hosts depends on the
Function at each start (503 while it fails); an add-on provider on containerd needs egress on to deliver; the index
holds about 100 bytes per revocation for 24 h.

## Open questions

- **A delivery forwarded between nodes**: decided with per-workload placement on feat/multi-node.
- **Revoking Bearer tokens**: a later decision on introspection, if a use comes.

## References

- [OpenID Connect Back-Channel Logout 1.0](https://openid.net/specs/openid-connect-backchannel-1_0.html), sections 2.4
  to 2.8.
- ADR-0335 Decisions 1, 3, 5, 6, 7, 9 and 10; ADR-0336 Decisions 2 and 3; ADR-0341 Decision 2; ADR-0243 Decision 5;
  ADR-0352 Decision 2; ADR-0353 Decisions 1 to 4; ADR-0376; ADR-0368 and ADR-0369 on feat/multi-node.
- rauthy v0.37.2: `backchannel_logout.retry_count` 100, `token_lifetime` 30 s, a client's token lifetime 60 to 86400 s.
- Feature issue: https://github.com/pyvvo/funcd/issues/1641; the rauthy add-on's part: https://github.com/pyvvo/funcd-addons/issues/60.
  Decided with the decider on 2026-12-20; #1628.
