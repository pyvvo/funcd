# ADR-0380 implementation review: claude-opus-5-6

- **ADR**: [ADR-0380](../adr/0380-the-operator-replaces-the-secrets-key-while-funcd-serves.md), the operator replaces the
  Secrets key while funcd serves
- **Feature row**: FEAT-0008/F285
- **Feature issue**: pyvvo/funcd#1658, closed by the PR that carries this work (`Fixes #1658`)
- **Work**: branch `feat/secrets-key`, a746fedc on bacd73d4 (v0.59.0)
- **Model**: claude-opus-5-6; the reviewer, a subagent outside the author's session, ran on the same model
- **Verdict**: **pass** in round 2, with two Minors open. Round 1, on 027e56f0, was changes-requested: 1 Blocker, 2 Majors,
  3 Minors

## What ran

By this review, through `scripts/agent/d`, on a746fedc unless a row says otherwise:

| Check | Result |
|---|---|
| `go build ./...` | exit 0 |
| `go test ./cmd/funcd`, whole | ok, 60.0 s |
| `go test ./pkg/funcd`, whole | ok, 75.2 s |
| `go test -race -count=2` on `internal/services/...`, `internal/upgrade`, `internal/kvstore/...` | ok, each |
| `TestScenarioKeyReplacedWhileServing`, with `-race -tags e2e` | ok; 1.85 s without `-race`, in round 1 |
| `golangci-lint` on the services, `internal/upgrade` and `cmd/funcd` | 0 issues |
| `just check-specs`, `check-behavior`, `check-hygiene` | exit 0, each |
| Round 1's two reproductions, on Badger: the export after a resumed move, and a pass with one unreadable value | both pass now |
| 6 mutations of the reworked code, by overlay, 3 runs each | 4 caught in every run, 2 survive (the Minors below) |
| 19 mutations, in round 1, on 027e56f0 | 16 caught, 2 survived (closed below), 1 did not compile (run again in round 2) |
| `go test -race` on the metastore, backup, restore, config and `aesgcm` packages, in round 1 | ok, each |

Run by the author, their logs read here: the containerd lanes `secret-writer` and `app-todo` passed on round 1's work. The
first shows the early refusal, a read and a write during the change, the line that ends it, and both languages reading back
under the new key alone.

`scripts/agent/gate.sh` has not run on a746fedc. It must pass before the push.

## Findings

### Minor, open (model): the test of "goes on with the other values" passes when the first error cancels the others

`TestReplacementGoesOnPastAValueItCannotMove` runs on the memory driver, which ignores a cancelled context. With
`errgroup.WithContext` put back in `resealStores`, which was round 1's second Major, it still passes. The code is right: the
same case on Badger leaves only the unreadable value. Running the test on Badger would hold it.

### Minor, open (model): nothing tests that an error of the metastore keeps the change open

With the metastore's error dropped from `Replacement.pass`, the tests of `internal/services/secret` pass, though funcd
would then log that nothing needs the previous key while a config Secret still does. The code joins both errors. A case with
a `store.KeyReplacer` that fails once would hold it.

### Closed in round 2 (all model)

| Round 1 | Closed by |
|---|---|
| 🔴 Blocker: the `SECRETS KEY` column broke `TestScenarioRestoreAnyPoint` and `TestScenarioNewerChainRefusedCommand` | their patterns name the column |
| 🟡 Major: a quarantine copy did not mark older versions as discarded, so an export after the change carried the plaintext that a cut move had left (Decision 5) | `copyKeys` sets `DropOlder` for a space with a `Copy`; `TestNoExportCarriesAValueOfBeforeTheChange` |
| 🟡 Major: one read or write error stopped the pass for the other values, 199 of 200 in the reproduction (Decision 4) | `resealStores` keeps each value's error, names it and goes on |
| Minor: two guide sentences promised the missing key's name for a config Secret too | both say which setting to correct, and the fingerprint for a Store's value |
| Minor: no test of the keys that an upgrade's generation names (Decision 6) | `TestUpgradeNamesThePreviousSecretsKey` |
| Minor: the pass's own mark was guarded by chance | the same export test, which exports in-process |

### Routed (not this work's)

None.

### ✅ Verified correct (keep it)

- The pass writes a Store's value only on the version it read, and a config Secret in the transaction that read it, with no
  new revision and no event.
- "Nothing needs the previous key" follows only a pass that met no error, and each backup asks for its keys before it reads.
- Every writer seals under the current key: a workload's write, the pass, the quarantine both ways, a namespace Restore.
- The start check covers the metastore, the Stores and the quarantine; `restore run` and `restore kv` refuse before they
  load, naming the fingerprint.
- The ADR's substance is unchanged since its acceptance, and each assertion of the design model has its oracle test.

### Definition of Done

11 of 12 items hold: the nine lines of the Review checklist, a test per scenario, and the lane. The gate on the final commit
is pending.

### Recommendation

Run the gate, then open the PR with `Fixes #1658`. The two open Minors are test-only and can go in the same PR.
