# ADR-0377 implementation review: claude-opus-5-5

- **ADR**: [ADR-0377](../adr/0377-the-edge-ends-a-session-the-provider-signs-out.md), the edge ends a session the
  provider signs out
- **Feature row**: FEAT-0018/F282
- **Feature issue**: pyvvo/funcd#1641, closed by the PR that carries this work (`Fixes #1641`)
- **Work**: commit 51c3ab1f on branch `docs/adr-0377-backchannel-logout` (PR #1642), after the acceptance 56c669d3
- **Model**: claude-opus-5-5; reviewed by the session that wrote it, under the decider's rule of no review agents, so not
  independent
- **Verdict**: **pass**, with no finding placed here

## What ran

| Check | Result |
|---|---|
| `go test -race` on `internal/edge/oidc`, `internal/dataplane` and the bridge and pin tests of `pkg/funcd` | ok; every `TestScenarioBcl…` and oracle test passes |
| The sign-in e2e tests (`-tags e2e`) | ok |
| `golangci-lint` on the touched packages | 0 issues |
| `just check-specs` | 30 specs, 0 failing; `backchannel-logout.fizz` passes with 236 states, its 5 mutants each fail |
| Mutants on the key lines | 9 of 9 fail a test |
| `go run ./scripts/behavior -check`, `just check-hygiene`, `just generate` | ok, clean, no diff |
| `scripts/agent/gate.sh` on f153cd74 | audit, linux, stress and a clean tree pass; ci-full failed on `TestScenarioMissingDataReported` alone, the known flake #1364 (5 of 5 alone); the Linux tests skipped (their VM was off), CI runs them |
| The rauthy add-on's two-Apps lane, `addon-rauthy-backchannel` (pyvvo/funcd-addons), on containerd with egress on, funcd at ddadc1c3, funcd-rauthy 0.4.2 | **pass** |

The lane, as Decision 8's real-platform case: funcd registered each App's client at rauthy with
`backchannel_logout_uri` `http://10.63.0.1:8081/.auth/backchannel-logout`, the bridge address (Decision 5); a user
signed in on both Apps; rauthy's session delete sent each client a logout token, which the edge checked, applied and
kept (200, no 503), and both sessions were refused (302); after funcd's stop and start, the first request with the old
session was refused (302) with no 200 between, the read-back having merged the kept record (Decision 7).

## Findings

None placed here.

### Routed (not this work's)
- **pyvvo/funcd-addons, fixed in funcd-addons#60's branch**: rauthy's HTTP client refuses plain-http URLs by default, so
  it could not reach the edge's bridge address (`builder error`); the add-on sets `HTTP_DANGER_UNENCRYPTED`. The
  revocations Function's `keep` answered nothing where its contract says an object (500, so the edge answered 503); it
  answers `{}`, and a test pins it.
- **Configuration, not a defect**: `kvstore.engine` defaults to `memory`, so the lane's first restart lost the kept
  records and the read-back rightly found none. The lane sets `badger`, the add-on's doc says the records outlive a
  restart only with it, and both repos gained the path-scoped rule `.claude/rules/kv-durability.md`.
- **Not reproduced, for the decider (uncovered)**: with funcd's own TLS on, both listeners serve HTTPS, so the
  registered bridge URI is `https://<bridge>:<port>` with the edge's certificate, which names no bridge address; a
  provider that verifies TLS, as rauthy does, could not deliver there. Decision 5 holds as tested, with plain http on
  the bridge.
- **Found on the way and fixed in this PR**: the duckdb runtime image no longer built from scratch on main
  ([fix-duckdb-pins](fix-duckdb-pins-claude-opus-5-5.md)).

## Verified correct (keep)

- **Decisions 1 and 2**: `POST /.auth/backchannel-logout` takes a form's `logout_token`, at most 64 KiB, checks it
  against candidate providers by issuer and audience, an OIDCClient's client ID included, with the provider's keys and
  algorithms, then `iat` within 2 minutes, the event, no `nonce`, and a `sid` or a `sub`; every failure is 400 with
  `invalid_request` and revokes nothing.
- **Decision 3**: a bridge caller is checked only against its namespace's providers, and gets 403 otherwise.
- **Decision 4**: the index revokes a `sid`, or every ID token of a `sub` issued at or before its cutoff, each for 24 h
  (`revocationRetention`), with no call on the request path; a delivery gets 200 only after the keep, 503 when the keep
  fails, and the revocation stays applied.
- **Decision 5**: the registration carries `backchannel_logout_uri` and `backchannel_logout_session_required` when
  discovery advertises support, with the bridge URL for an add-on provider where egress runs and none elsewhere; a
  changed URI brings the PUT.
- **Decisions 6 and 7**: `revocationsFunction` (`RevocationsFunctionNotFound` while missing), the keep and list events,
  the read-back that merges rather than replaces, one at a time per provider, retried no sooner than 1 s, and 503 while
  it fails.
- **Design model**: the oracle markers of `NoAcknowledgedRevocationServed`, `ARecordOutlivesItsToken` and
  `ALogoutTakesEffect` sit on passing tests.

## Checklist

All 7 Review checklist items hold, and the *Done when* items: every scenario test passes under `-race`,
`just check-specs` passes, and the two-Apps e2e passes against a build of this branch. The gate ran with one known
flake; CI runs on the PR before it is queued.

## Recommendation

Stamp ADR-0377 `Implemented` and F282 `implemented`.
