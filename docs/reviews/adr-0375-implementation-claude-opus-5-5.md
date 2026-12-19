# ADR-0375 implementation review: claude-opus-5-5

- **ADR**: [ADR-0375](../adr/0375-funcd-generates-an-oidcproviders-session-key-when-none-is-set.md), funcd generates an
  OIDCProvider's session key when none is set
- **Feature row**: FEAT-0018/F280
- **Feature issue**: pyvvo/funcd#1629, closed by the PR that carries this work (`Fixes #1629`)
- **Work**: branch `feat/adr-0375-session-key`, commit f09e4f3f on 162a48e0 (the acceptance), on main 70e0bc6d
- **Model**: claude-opus-5-5
- **Verdict**: **pass**, with one Minor placed here

## What ran

All through `scripts/agent/d`, on the branch head:

| Check | Result |
|---|---|
| `go build ./...` | exit 0 |
| `go vet ./api/types/v1alpha1/... ./internal/edge/oidc/...` | exit 0 |
| `go tool golangci-lint run` on the same packages | 0 issues |
| `go test -race -count=1` on the same packages | ok, both packages |
| The six scenario tests and `TestOIDCProviderSessionSecretName`, `-race -v` | each `--- PASS` |
| `just check-behavior` | exit 0 |
| `just check-hygiene` | clean |

Not run here: `scripts/agent/gate.sh` and the e2e suite, since the host was on battery. The ADR's *Done when* names the
gate and CI; CI runs both on the PR, and the PR must be green before it is queued.

## Findings

### Minor

1. **Two reasons of the generated Secret have no test.** The Implementation plan asks for "unit tests of the name and
   of each reason". `SecretIssueFailed` for the session Secret (a failed create in `Reconciler.pass`,
   `internal/edge/oidc/reconcile.go:135-141`) and `SessionKeyInvalid` on an owned generated Secret with no or a short
   `SESSION_KEY` (`internal/edge/oidc/provider.go`, the `!ok && !generated` branch falling to the length check) are
   reached by no test: `ReasonSecretIssueFailed` is asserted only for the client Secret (`reconcile_test.go:246`),
   and `ReasonSessionKeyInvalid` only for a set `sessionSecret` (`session_key_test.go:124`, `oidc_test.go:353`). The
   code reads right against Decision 10; a test would pin it. Attribution: `model`.

### Routed (not this work's)

None.

## Verified correct (keep it)

- **Contracts**: `SessionSecret` carries `omitempty` and the ADR's `doc` text verbatim; `SessionSecretName()` returns
  the field, else `revisionLabel(name, "session")`, the same shortening `ClientSecretName()` uses. Validation drops
  only the required check; the name is still checked as a DNS label when set. The OpenAPI document and the spec page
  follow (`sessionSecret` no longer required).
- **Decision 1**: the reconciler and the edge read the one Secret `SessionSecretName()` (`provider.go` `read`), and
  both run the same `source.check()` (`oidc.go:223`, `oidc.go:710`, `reconcile.go:143`), so the edge never seals a
  cookie with a key the reconciler would refuse.
- **Decision 10**: with the field unset, the order is `SessionSecretMissing` while absent (naming the generated
  Secret), `SecretNotOwned` on a Secret without the provider's current-UID marker (`ownedstore.Marked`), then
  `SessionKeyInvalid`; a failed create is `SecretIssueFailed`. With the field set, the messages and reasons are
  ADR-0335's, and no marker is required.
- **Decision 11**: `createSessionSecret` runs only when the read found nothing, uses `crypto/rand` for 32 bytes, sets
  `ownedstore.Refs(p, v1.DeletionDelete)` and calls `store.Create`, so a Secret that appeared meanwhile fails the
  create instead of being written over. The owner collector already holds the pair (OIDCProvider, Secret)
  (`internal/gc/gc.go:42`), which `TestPairsCoverEveryControllerRef` covers.
- **Scenarios**: each has its named test, un-skipped and passing: `TestScenarioOidcSessionKeyGenerated` (owned 32-byte
  key, a sign-in whose cookie the next call opens), `…Kept` (a second pass and a new gate keep the key and the
  session), `…NotOwned` (foreign Secret left alone, 503, nothing reaches the app), `…Renewed` (503 while absent with
  `SessionSecretMissing`, a new key, the old session redirected to the provider), `…Set` (ADR-0335's reasons, no
  Secret written), `…Collected` (controller reference to the provider, `BlockOwnerDeletion`).
- **Review checklist**: all five items hold.
- **Behavior rows**: `docs/behavior/security.md` gains the two rows the ADR names and the "cannot serve" row points at
  them; `just check-behavior` passes.
- **Docs**: the sign-in example drops its hand-made Secret and `sessionSecret`, and the guide explains the generated
  key and how to bring one's own.
- **Tracking**: the ADR's only edit in the implementation commit is the status bump; F280 was at `reviewing`.
- **Conventions (ADR-0002)**: `api/fault` for the type-assertion error, ctx first, no `panic`, no new magic number
  (`sessionKeyBytes` reused), imports at the top.

## Recommendation

Pass: stamp ADR-0375 `Implemented` and F280 `implemented`. The Minor can be picked up in a follow-up test commit; it
blocks nothing. The PR closes #1629 and must pass the gate and CI before it is queued.
