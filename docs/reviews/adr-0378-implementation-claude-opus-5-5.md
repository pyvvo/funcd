# ADR-0378 implementation review: claude-opus-5-5

- **ADR**: [ADR-0378](../adr/0378-an-app-asks-the-edge-for-a-fresh-sign-in.md), an App asks the edge for a fresh
  sign-in at the provider
- **Feature row**: FEAT-0018/F283
- **Feature issue**: pyvvo/funcd#1646, closed by the PR that carries this work (`Fixes #1646`)
- **Work**: commit f153cd74 on branch `docs/adr-0377-backchannel-logout` (PR #1642), after the acceptance f38335c8
- **Model**: claude-opus-5-5; reviewed by the session that wrote it, under the decider's rule of no review agents, so not
  independent
- **Verdict**: **pass**, with no finding placed here

## What ran

| Check | Result |
|---|---|
| `go test -race` on `internal/edge/oidc`, `internal/dataplane` and the pin tests of `pkg/funcd` | ok; `TestScenarioFreshSignInPrompt`, `…MaxAge`, `…StaysElsewhere`, `…Cancelled`, `…ReturnLimited`, `…NoStance` and `TestFreshSignInPinned` pass |
| `golangci-lint` on the touched packages | 0 issues |
| Mutants on the key lines | 6 of 7 fail a test; the seventh, the unsanitized `return`, is equivalent: the router's `/` rule takes every path, and the callback sanitizes again |
| `go run ./scripts/behavior -check`, `just check-hygiene`, `just generate` | ok, clean, no diff |
| `scripts/agent/gate.sh` on f153cd74 | as ADR-0377's review says: one known flake (#1364), the rest passing |
| *Done when* against rauthy under `funcdctl dev` | pass: pyvvo/funcd-addons' `just e2e` with `FUNCD_SRC` at this branch, 46 of 46 checks, F283 among them: `max_age 0; 200; auth_time 1797792187 then 1797792188` |

## Findings

None placed here.

## Verified correct (keep)

- **Decision 1**: `/.auth/login?return=<path>` resolves the stance of `return`'s path, the root's when it is empty, and
  redirects with a new state cookie; a path with no `oidc` stance gets 404, and `return` never leaves the host's own
  paths.
- **Decision 2**: `prompt=login` passes through, and `max_age` from 0 to 86400 goes into the state; anything else is 400.
- **Decision 3**: with `max_age`, the callback refuses an ID token with no `auth_time` or an older one, allowing 60 s of
  skew (`authTimeSkew`), with a new sign-in at the provider.
- **Decision 4**: the earlier session stays until the callback, and sessions on other hosts are untouched.
- **Docs**: the sign-in guide's "Ask for a fresh sign-in" section and the behavior row of `/.auth/login`.

## Checklist

All 5 Review checklist items hold, and the *Done when* items: every scenario test passes under `-race`, and a fresh
sign-in against rauthy under `funcdctl dev` returns a recent `auth_time`. CI runs on the PR before it is queued.

## Recommendation

Stamp ADR-0378 `Implemented` and F283 `implemented`.
