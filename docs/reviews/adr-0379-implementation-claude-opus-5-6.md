# ADR-0379 implementation review: claude-opus-5-6

- **ADR**: [ADR-0379](../adr/0379-a-secret-of-type-store-holds-what-workloads-write.md), a Secret of type Store holds what
  workloads write
- **Feature row**: FEAT-0008/F284
- **Feature issue**: pyvvo/funcd#1654, closed by the PR that carries this work (`Fixes #1654`)
- **Work**: branch `feat/secret-store`, fb7b19c8 on ae76df25 (v0.58.1)
- **Model**: claude-opus-5-6; the reviewer, a subagent outside the author's session, ran on the same model
- **Verdict**: **pass** in round 2, with one Minor open. Round 1, on 7d30db50, was changes-requested: 3 Majors, 3 Minors

## What ran

By this review, through `scripts/agent/d`, on fb7b19c8:

| Check | Result |
|---|---|
| `go build ./...`, and `go vet` on the provider, the services and `cmd/funcdctl` | exit 0 |
| `go test -race` on the provider, the services, ownedstore, app, controlplane, workload backup, API types, workflow and function packages | ok, each |
| The `pkg/funcd` e2e tests of Stores and Secrets, with the Lake restart test | ok, 27.0 s |
| `just check-behavior`, `check-specs`, `check-hygiene` | pass, 29 specs, clean |
| Round 1's reproductions: a restart with an unreadable Store, for a Lake and for an add-on object | `Pending`, `BindingResolveFailed`, no engine started, no address |
| Round 1's Workflow owners: a step, a name that is no step, a Job | accepted, refused, refused, as for `sql` |
| 13 mutations of the reworked code, by overlay | 12 caught, 1 survives (the Minor below) |
| 10 mutations of the sealing, permission, quota, reclaim, backup, wait and owner code, in round 1, on 7d30db50 | 10 caught |

Reported by the author, not run here:
- the `secret-writer` lane on containerd passed, before fb7b19c8;
- the whole e2e suite passed on 7d30db50 in 421.9 s, after two runs that each failed one test listed in the flake tracker
  (#1142);
- lint and all unit suites pass on fb7b19c8.

`scripts/agent/gate.sh` has not run on fb7b19c8. It must pass before the push.

## Findings

### 🟡 Minor, open (model): nothing tests that a failed key lookup is `Unavailable`

`Entries.Has` (`internal/services/secret/entries.go`) turns the KV engine's error into `Unavailable`, which makes a Lake that
declares keys keep its engine or wait. Badger's own error is `Internal`. With the conversion removed, the unit tests of
`secret`, `lake` and `ownedstore` and the `pkg/funcd` e2e tests named Lake, Secret, Store or Addon all pass: the Lake's unit
test injects an error that is `Unavailable` already, and `TestLakeWaitsForItsStoreAfterARestart` makes the Store `Pending`,
where the lookup succeeds and `Env` fails. The code is right; a case of `Entries.Has` over a KV engine that fails would
hold it.

### Closed in round 2 (all model)

| Round 1 | Closed by |
|---|---|
| 🟡 Major: after a restart, a Lake or an add-on object whose Store cannot be read stayed `Ready` with no engine (Decision 11) | `provider.Engines` remembers what each engine of this process read, so no stored status is evidence |
| 🟡 Major: a Workflow's Store took an owner that is not a step (Decision 8) | `validateOwnedStores` checks it |
| 🟡 Major: the Stores of a Function's, a Job's and a Workflow's root, and the refused API write, had no test that failed without them (Decisions 8 and 9) | `TestRootsWriteTheStoresTheyDefine`, `TestMaterializeWritesTheStoresItDefines`, `TestReplaceGuardCoversEveryStoreKind` |
| Minor: a config Secret's old `owner` counted in the App's wait (Decision 1) | `secretGaps` gives a Store's owner only |
| Minor: `funcdctl app delete` never listed a deleted Store | `newAppTree` lists Secrets for an App with a Store, and keeps the Stores |
| Minor: three behaviors with no failing test | the pre-hook, probe and quarantine tests |

### Routed (not this work's)

- **The ADR's text, to the decider.** Decision 5's clause "the server's configuration decides this, not the phase stored on
  the object" entered in the edit that accepted the ADR, so the judge, whose pass the Status line cites, did not see it. It
  agrees with the rest of the Decision, and the code follows it. The Implementation plan's third step was changed after the
  acceptance and is back to its accepted order; `frp-bunny` was released first all the same, since funcd validates the
  examples it pins.
- **`infrastack` and `funcdctl infra outputs`** (Decision 12) follow funcd's release, in funcd-addons.
- **The key's replacement**: ADR-0380.

## Review checklist

| Item | Holds | Evidence |
|---|---|---|
| An apply changes no entry; no answer, event or status carries one | yes | `TestScenarioApplyKeepsEntries`, `TestScenarioStoreEntryRoundTrip`; the error and log paths name keys only |
| A write to a config Secret is 403 with every role; `owner`, `data` and a changed `type` are refused | yes | `TestScenarioConfigSecretRefusesAWrite`, `TestSecretTypes`, `TestSecretTypeNeverChanges`; two mutations caught |
| Each row of Decision 5 has a test; no plain value without the opt-in or in an unsealed KV backup | yes | `TestSecretStoreModeOfAConfig`, `TestSealerModes`, `TestUnsealedKVBackupOfPlainStores` |
| A value is sealed with its record's key and opens nowhere else | yes | `TestSealerOpensOnlyItsOwn`; mutation caught |
| 404 only for a missing key; reads that name no Secret open no Store | yes | `TestScenarioMissingIsNotFailed`, `TestStoreRoutes` |
| A defined Store never stops its pass; `keys` only where Decision 8 allows | yes | `TestSecretGaps`, `TestDefinedStoreAtARoot` |
| Guard, quarantine, quota, export and load are KV's code | yes | `kv.Space`, `Reclaimer`, `AdmitPut`, `CheckCaps`, `kvStores`. The delete guard is an admission of its own, as each store kind's is, over the shared `KVProber` |
| A config Secret is in no Backup; a Store restores under another key | yes | `TestResolveSecretStores`, `TestScenarioStoreRestoresElsewhere` |
| `key-write.fizz` is gone; ADR-0327's tests are changed where the behavior stays | yes | the tree; the tests removed cover the conditional update and the old apply |

Definition of done: each of the ten scenarios has its named test, and the lane passed. The gate on fb7b19c8 is pending, so
11 of 12 items hold.

## Verified correct (keep)

- One `Space` value gives Stores all of KV's reclaim and quarantine, under roots that no KVStore can reach.
- The sealer binds each value to its record, names no value in an error, and still opens the plain values an earlier opt-in
  left, so a Backup copies them.
- An unsealed KV backup is refused by the configuration and by the records found, the quarantine's included.
- `Engines.OrKept` lets the pass go on, so an engine that died during the outage is started again and an old key pair is
  renewed; it compares the object's UID, a teardown forgets, and `observedGeneration` stays at what was read.
- The lane proves that its search sees the records before it says that no plaintext is there.

## Recommendation

Pass: ADR-0379 to `Implemented` and F284 to `implemented`. Before the push, run the gate on the final commit. Add the
`Entries.Has` case when convenient.
