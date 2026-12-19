# ADR-0376 implementation review: claude-opus-5-5

- **ADR**: [ADR-0376](../adr/0376-an-app-declares-its-own-sign-in-client.md), an App declares its own sign-in client,
  which its Routes name
- **Feature row**: FEAT-0018/F281
- **Feature issue**: pyvvo/funcd#1630, closed by the PR that carries this work (`Fixes #1630`)
- **Work**: branch `feat/adr-0376-oidc-client`, commit a2c54043 on 3e79169c (the acceptance), on ADR-0375's branch
- **Model**: claude-opus-5-5, an implementer subagent; this review ran in the session that orchestrated it, which wrote
  none of the code, as the decider asked
- **Verdict**: **pass**, with no finding placed here

## What ran

All through `scripts/agent/d`, on a2c54043:

| Check | Result |
|---|---|
| `go build ./...` | exit 0 |
| `go vet` on the 13 touched packages, `pkg/funcd` and `cmd/funcdctl` | exit 0 |
| `go tool golangci-lint run` on the same packages | 0 issues |
| `go test -race -count=1` on the 13 touched packages | ok, each |
| The nine scenario tests, `-race -v` (the e2e ones with `-tags e2e`, the live view with `-tags dev`) | each `--- PASS`, the slowest 0.54 s |
| The existing sign-in e2e tests, `-run TestScenarioOidc -tags e2e` | ok |
| `just check-behavior` and `just check-hygiene` | exit 0, clean |
| `just generate` | no diff |
| The docs site, `FUNCD_DIR=<this branch> yarn docs build` in funcd-frontend | exit 0, no broken link or include; the five `oidcclient` API pages prerendered |
| *Done when* against rauthy under `funcdctl dev` (rauthy at funcd-addons e2f5f2a) | passed: see below |

The rauthy check, run by the implementer on its own ports and dev key:
- an OIDCProvider with no `sessionSecret` got its generated `sso-session` (ADR-0375);
- the App's OIDCClient reached `Ready` with `ClientSynced=True`, while the provider stayed `Pending`, `Unused`, as
  `oidc-only-app-clients` says;
- rauthy held the client under the name `Notes` with the App host's callback only;
- a sign-in through rauthy's login went through funcd's gate with that client ID;
- a new `displayName` reached rauthy at the next pass, under the same client ID, which also shows that rauthy's read
  returns `client_name`.

Not run here: `scripts/agent/gate.sh` and the whole e2e suite, since the host was on battery. CI runs both on the PR,
which must be green before it is queued.

## Findings

None placed here.

### Routed (not this work's)
- **docs/behavior/apps.md is at its size cap.** The chapter held 16381 of 16384 bytes before this change, and the new
  row fits only after its note was tightened. The next row needs the chapter split (the behavior registry's upkeep).

## Verified correct (keep)

- **Decision 1**: the kind's fields, the 100-character `displayName`, `ClientSecretName()` defaulting to the client's
  name, and validation that leaves existence to the reconciler.
- **Decision 2**: `oidcClients` entries shaped as every section's (`name`, `ref`, the spec inline), written before the
  parts that name them; the owner pairs (App, OIDCClient) and (OIDCClient, Secret); `app delete` removes both
  (`TestScenarioOidcAppClientDeleted`, through the real owner collector).
- **Decision 3**: `client` in the stance, refused outside mode `oidc`; one `router.StanceRefusal` gives
  `ProviderNotFound`, `ClientNotFound` and `ClientMismatch` to Routes, Functions, add-on objects and Namespaces, in place
  of four copies of the provider check; `ClientConflict` comes after `ProviderConflict`, an entry that uses two clients
  itself included.
- **Decision 4**: the gate signs in, exchanges and retries, checks `aud` and seals cookies with the host's client, and a
  host whose client is not usable answers 503, never the provider's own client; the callback opens the state cookie
  with whichever of the provider's clients sealed it.
- **Decision 5**: one registration path for both kinds; the provider keeps the hosts that name no client; the
  `client_name` trigger and its guard for a read that leaves the name out; `ClientSecretMissing` holds no client back;
  `ProviderNotFound` and `ProviderNotReady`; a discovery with no `registration_endpoint` fails the registration.
- **Decision 6**: a developer of the namespace may create an OIDCClient and a viewer gets 403, over the API
  (`TestScenarioOidcClientRights`), which also covers the kind's `stampTypeMeta` case.
- **Decision 7**: the live view's row (`TestScenarioOidcClientLiveView`).
- **Docs**: the guide's section "An App's own client", the spec pages, the OIDCClient API reference, the example and
  the behavior rows.
- **Self-review**: 12 mutants on the key lines, each failing a test.

## Checklist

All 7 Review checklist items hold, and 2 of the 3 *Done when* items: every scenario test passes under `-race`, and
the sign-in works against rauthy under `funcdctl dev`. The gate and CI wait for the PR.

## Recommendation

Stamp ADR-0376 `Implemented` and F281 `implemented`; open the PR once ADR-0375's merge lands on main, and queue it when
its CI is green.
