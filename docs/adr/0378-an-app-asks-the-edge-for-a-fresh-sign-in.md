# ADR-0378: An App asks the edge for a fresh sign-in at the provider

- **Status**: Implemented (2026-12-20), review passed with no finding, and a fresh sign-in against rauthy under
  `funcdctl dev` returned a recent `auth_time` ([report](../reviews/adr-0378-implementation-claude-opus-5-5.md));
  Reviewing (2026-12-20, implemented); Accepted (2026-12-20), by the decider after the brief, with `max_age` from 0 to 86400 and `authTimeSkew`
  60 s as proposed; not judged by an independent judge, at the decider's word of no subagent; Proposed (2026-12-20)
- **Date**: 2026-12-20
- **Deciders**: green-0-rabbit
- **Tags**: edge, auth, oidc, apps
- **Realizes**: [FEAT-0018/F283](../feat/0018-feat-addons.md) (a fresh sign-in)
- **Supersedes (in part)**, with back-links at acceptance:
  [ADR-0335](0335-the-edge-signs-users-in-with-an-openid-connect-provider.md) Decision 3 (`/.auth/` gains `login`:
  Decision 1) and Decision 4 (a sign-in may ask the provider for a fresh authentication, and the callback then checks
  `auth_time`: Decisions 2 and 3)
- **Relates to**: [ADR-0377](0377-the-edge-ends-a-session-the-provider-signs-out.md) (a sign-out elsewhere), #1628

## Context & Need

Some actions need a recent sign-in: IAM Studio's spec 0103 marks a delete `requires: recentSignIn` and reads the ID
token's `auth_time`. The edge gives an App no way to ask for one. Its sign-in redirect sends a state, PKCE and a nonce,
with no `prompt` and no `max_age` (ADR-0335 Decision 4), so with the provider's session alive a page load signs in
silently and keeps the earlier `auth_time`: rauthy's is the user's last real authentication, its `last_login`. The only
way today is `/.auth/logout`, then a page load, which ends the provider's session (#1628), so every App's session too
(ADR-0377), and loses the page's state. OpenID Connect Core §3.1.2.1 has the answer: `prompt=login` makes the provider
authenticate the person again, and `max_age` does when the last authentication is older; rauthy honors both, as
Keycloak and Auth0 do.

## Scenarios

The namespace is `staging`, with the OIDCProvider `sso` and the Route `notes` on `notes.example.com`, whose stance is
`oidc` with `sso`. A user signed in an hour ago, and the provider's session is alive, unless a scenario says otherwise.

- `scenario: fresh-sign-in-prompt`. *When* the App sends the browser to
  `/.auth/login?return=/notes/7/delete`, *Then* the edge sends it to the provider with `prompt=login`; after the person
  enters their credentials, the session's ID token carries a recent `auth_time` and the browser lands on
  `/notes/7/delete`.
- `scenario: fresh-sign-in-max-age`. *When* the App sends the browser to `/.auth/login?max_age=300&return=/`, *Then* the
  edge asks the provider with `max_age=300`, and the callback refuses, 401, an ID token whose `auth_time` is missing or
  older than 300 seconds.
- `scenario: fresh-sign-in-stays-elsewhere`. *Given* the user is signed in on `tasks.example.com` too, *When* they
  complete a fresh sign-in on `notes.example.com`, *Then* their session on `tasks.example.com` is unchanged.
- `scenario: fresh-sign-in-cancelled`. *When* the person cancels at the provider, *Then* the callback answers 401 and the
  earlier session still signs requests in.
- `scenario: fresh-sign-in-return-limited`. *When* `return` names another host, a path under `/.auth/` or no path,
  *Then* the browser lands on `/` after the callback.
- `scenario: fresh-sign-in-no-stance`. *When* `return`'s path asks for no sign-in on that host, *Then* the edge
  answers 404 and sends nobody to the provider.

## Scope

In: the `/.auth/login` path, its two parameters, the callback's `auth_time` check. Out: an App's own claim checks
(`auth_time` reaches it in the principal's claims, ADR-0335 Decision 8); step-up with `acr_values`; a fresh sign-in
that a response header of the App starts (Alternatives).

## Constraints & Decision drivers

The person stays signed in everywhere else. No open redirect. The same state, nonce and PKCE as a sign-in. Reuse:
ADR-0335's redirect, state cookie and callback, its `firstPath` rule for where a sign-in returns, and the data plane's
stance resolution for a path (ADR-0335 Decision 2).

## Alternatives considered

| Option | Verdict |
|---|---|
| **`/.auth/login` with `prompt=login` or `max_age`, on the host's stance** ✅ | Chosen: one more parameter on the sign-in the edge already runs; nothing else ends |
| `/.auth/logout`, then a page load | Rejected as the answer: it signs the person out of every App and loses the page's state |
| The App sends the browser to the provider itself | Rejected: it holds neither the edge's client nor its state cookie, so the callback could not finish |
| A response header of the App, such as `X-Funcd-Reauthenticate`, that the edge turns into the redirect | Rejected for now: it hides a redirect behind an answer, and an App navigates the browser anyway |
| `prompt=login` on every sign-in | Rejected: every page load after a session's end would ask for the password |

## Decision

1. **The path.** The edge serves `GET /.auth/login` on every host, as `/.auth/logout` (ADR-0335 Decision 3). Its
   `return` is where the sign-in lands, kept to the host's own paths by `firstPath`'s rule: one that does not start
   with `/`, starts with `//` or `/\`, or lies under `/.auth`, lands on `/`; none lands on `/`. The data plane resolves
   the stance of the entry that `return`'s path matches on the host, as for a request to that path (ADR-0335 Decision
   2), and the gate redirects with that entry's provider and client; a path whose stance is not `oidc` gets 404
   `no sign-in on "<path>"`. A pinned caller (ADR-0353 Decision 4) is served only a stance of its namespace.
2. **The redirect** is ADR-0335 Decision 4's, with a new state cookie, plus `prompt=login`, or, with
   `max_age=<seconds>` (a whole number from 0 to 86400), `max_age` in its place. The state cookie also holds that
   `max_age`. The session cookie stays until the callback replaces it, so a cancelled sign-in leaves the earlier
   session signing requests in.
3. **The callback** runs ADR-0335 Decision 4's checks, and with a `max_age` in the state, also refuses, 401, an ID token
   with no `auth_time` or one older than `max_age` plus `authTimeSkew` (60 s, new), as Core §3.1.2.1 asks of a client.

## Design model

None. The decision adds one parameter to ADR-0335's sign-in and one check at its callback: no new state, timer, race or
delivery.

## Behavior rows

- **calls.md**: the row "A path under `/.auth/`" gains `login` (Decision 1); a row "`/.auth/login`" (Decisions 1 to 3).

## Temporary workarounds

None.

## Contracts

```text
GET /.auth/login?return=/notes/7/delete             → 302 to the provider, prompt=login
GET /.auth/login?max_age=300&return=/notes/7/delete → 302 to the provider, max_age=300
GET /.auth/login?return=/public                     → 404 when /public asks for no sign-in
```

```go
// internal/edge/oidc/oidc.go: stateData gains (new):
MaxAge *int64 `json:"maxAge,omitempty"`

// The Gate gains (new), called by the data plane with the stance of return's path:
func (g *Gate) FreshSignIn(w http.ResponseWriter, r *http.Request, ns v1.NamespaceName, a router.OIDCAuth, returnTo string)
```

| Consumes | Exposes |
|---|---|
| The host's stance for `return`'s path | `GET /.auth/login` with `return` and `max_age` |
| The provider's `auth_time` claim | The callback's 401 for a stale `auth_time`; named value `authTimeSkew` 60 s |

## Implementation plan

- `internal/edge/oidc`: `loginPath`, `FreshSignIn` over `redirect` with the extra parameter, `stateData.MaxAge`, the
  callback's check; `internal/dataplane`: `/.auth/login` resolves `return`'s stance and calls `FreshSignIn`.
- `internal/testkit/oidcprovider`: `prompt` and `max_age` on the authorization request, and `auth_time` in the ID token.
- Docs: the sign-in guide's "Ask for a fresh sign-in" section; the behavior rows above.
- **Tests**: `TestScenarioFreshSignInPrompt`, `...MaxAge`, `...StaysElsewhere`, `...Cancelled`, `...ReturnLimited`,
  `...NoStance`, with the fake provider; the data plane's resolution in `internal/dataplane`'s tests.
- **Done when**: every scenario test passes under `-race`, a fresh sign-in against rauthy under `funcdctl dev` returns a
  recent `auth_time`, and `scripts/agent/gate.sh` and CI are green.

## Review checklist

- [ ] `/.auth/login` redirects with the stance of `return`'s path, `prompt=login` or `max_age`, and a new state cookie.
- [ ] `return` never leaves the host's own paths; a path with no `oidc` stance gets 404.
- [ ] With `max_age`, the callback refuses a missing or stale `auth_time`.
- [ ] The earlier session is unchanged until the callback, and sessions on other hosts are unchanged.
- [ ] Each Scenario has its named, passing test; the behavior rows are in.

## Consequences

**Positive**: an App asks for a recent sign-in in one navigation, and the person stays signed in everywhere else.
**Negative (accepted)**: the App navigates the browser to the path, so a pending form's input is the App's to keep;
a provider that ignores `prompt` and `max_age` signs in silently, which the `max_age` check then refuses.

## Open questions

None.

## References

- OpenID Connect Core 1.0, §3.1.2.1 (`prompt`, `max_age`) and §2 (`auth_time`); rauthy v0.37.2's `/authorize`
  (`src/api/src/oidc.rs`: `prompt=login` or `max_age` forces a new session).
- ADR-0335 Decisions 2, 3, 4 and 8; ADR-0353 Decision 4; ADR-0377; #1628.
- Feature issue: https://github.com/pyvvo/funcd/issues/1646. Asked by the decider on 2026-12-20, from IAM Studio's spec
  0103.
