# ADR-0340 and ADR-0341 amendment review: claude-opus-5-5

- **ADRs**: [ADR-0340](../adr/0340-an-addon-declares-settings-kinds.md) Decision 1 and
  [ADR-0341](../adr/0341-a-function-applies-a-targets-settings.md) Decisions 1 and 2, amended in place on 2026-12-20 by
  the decider on [#1647](https://github.com/pyvvo/funcd/issues/1647) (option A): a settings kind's `refs` name an
  OIDCClient, whose client ID each call sends
- **Issue**: pyvvo/funcd#1647, closed by the PR that carries this work (`Fixes #1647`)
- **Work**: commit 6e787018 on branch `docs/adr-0377-backchannel-logout` (PR #1642)
- **Model**: claude-opus-5-5; reviewed by the session that wrote it, under the decider's rule of no review agents, so not
  independent
- **Verdict**: **pass**, with no finding placed here

## What ran

All through `scripts/agent/d`, on 6e787018:

| Check | Result |
|---|---|
| `go build ./...` | exit 0 |
| `go vet` and `golangci-lint` on `api/types/v1alpha1` and `internal/services/addon` | exit 0, 0 issues |
| `go test -race -count=1` on both packages | ok |
| `TestScenarioSettingsRefSent`, `TestSettingsWithoutRefsSendNone`, `TestAddonValidateSettingsRefs` | each `--- PASS` |
| `just generate` | the OpenAPI spec and the Add-ons spec page gain `refs`, nothing else |
| `go run ./scripts/behavior -check`, `just check-hygiene` | ok, clean |
| 5 mutants on the key lines | each fails a test |

The mutants: the ref never set, the digest without the refs, no requeue while a client is missing, and the kind check
and the one-segment check of a ref removed.

## Findings

None placed here.

### Routed (not this work's)
- **pyvvo/funcd-addons**: RauthyClientBranding takes `client` (its Function, contract and tests are written, 14 tests
  pass), and its Addon entry lists the ref once a funcd release carries `refs`, since an earlier funcd refuses the
  field. That lands with funcd-addons#60's pin of this release.

## Verified correct (keep)

- **ADR-0340 Decision 1 (amended)**: `AddonSettings.Refs`, each `AddonRef` a field directly under `spec.config`, other
  than the target and the other refs, naming `OIDCClient`; any other is refused with 400 at the Addon's admission.
- **ADR-0341 Decision 1 (amended)**: the digest holds each ref's client ID, so a client ID that shows or changes brings a
  call; while a named client is missing or holds no ID, the pass returns `refPoll` (5 s), a named constant whose value
  shows in the add-ons chapter's block.
- **ADR-0341 Decision 2 (amended)**: an object carries `refs` only for a kind that lists refs, so every other kind's
  call keeps the shape its contract checks (`TestSettingsWithoutRefsSendNone`); the value is `{"clientId": …}`, a
  fixed projection that a closed contract can describe.
- **In-place form**: the header line names the issue, each changed decision, scenario, contract, plan and checklist
  line is marked `(amended 2026-12-20)`, both ADRs stay `Implemented`, and no feat row was added.
- **Docs**: the guide's settings kinds section and the call's description, and one behavior row under 400 bytes.

## Checklist

The amended checklist lines hold: only a kind with `refs` sends `refs`, a missing client sends no ref and the pass looks
again within `refPoll`, and a bad ref refuses the Addon with 400.

## Recommendation

Pass; ship with PR #1642.
