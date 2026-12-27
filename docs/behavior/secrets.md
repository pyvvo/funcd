# Secrets

Status words and how to read this: [the index](README.md).

Kinds: Secret.

```mermaid
stateDiagram-v2
    [*] --> Bound : a read, a readiness check or a write names a Secret its workload binds
    [*] --> Refused : a call names a Secret its workload does not bind
    Bound --> Refused : a write on a config Secret
    Bound --> cedar : secret::read, or secret::write on a Store
    cedar --> Refused : no permit, or a forbid
    cedar --> Waiting : a permit, and a Store that takes no value
    cedar --> Served : a permit and no forbid
    Served --> [*]
    Waiting --> [*]
    Refused --> [*]
```

A workload reads the Secrets it binds: the binding is the read grant, and a namespace Policy forbid revokes it (ADR-0321). The
type says who writes. A config Secret (`Opaque`, the default) holds what people write in its manifest. A `Store` holds what
workloads write: its owner and the workloads a writer role names (ADR-0327, ADR-0379). A Store's entries sit in the KV engine, each
sealed under `secrets.encryptionKeyFile`, and nobody reads one through the API; people's reads of a config Secret stay RBAC's:
[Security](security.md). A Store is deleted, quarantined, copied and limited as a KVStore: [Services](services.md),
[Disaster recovery](disaster-recovery.md), [Limits](limits.md). A Lake's forbidden Secret: [Services](services.md); a failed
readiness check: [Workers](workers.md). New words: Bound, Served, Waiting, Refused.

| Where | What happens | Time | You see | Status | Source |
|---|---|---|---|---|---|
| `get(key)` or `list()` of `ctx.secret` | Asks funcd on each read, with no cache, and Cedar decides each bound Secret as the Function: a changed config Secret shows at the next read, at a round trip per read. It opens no Store | none | the new value, no restart | decided | ADR-0249 Decision 2 and Consequences, ADR-0379 Decision 6, `TestScenarioSecretReadLive` |
| `get(name, key)` or `list(name, prefix)` | Reads one bound Secret of either type; a Store's entry as its last put left it | none | the value; `undefined` or `None` for a key that does not exist, and an error for any other failure | decided | ADR-0379 Decision 6, `TestScenarioStoreEntryRoundTrip` |
| A Policy forbids a Function's read of a bound Secret | Each next `ctx.secret` read fails, of any key, and readiness fails ([Workers](workers.md)): with no ready replica it is `Degraded`, its calls held | the next read; `runtime.supervisionPeriod` 10 s | 403 `cedar: forbidden by policy <id>`; `DependencyNotReady` | decided | ADR-0321 Decisions 3 and 4, `TestScenarioSecretForbidReadiness` |
| A bound Secret is missing | The Function waits; a worker already serving goes on, and its reads fail; a Secret applied later is found at the re-check | `controller.referentPollInterval` 2 s | `Pending`, `SecretNotFound`, then `SecretKeyMissing` while a declared key is absent; 403 to the worker | decided | ADR-0248 Decision 6, ADR-0379 Decision 6, `TestScenarioSecretMissingUnchanged` |
| A bound Secret value that is not UTF-8 or holds a NUL | No worker starts; a corrected Secret does not clear it until the Function changes or funcd restarts | none | `Failed`, `SecretResolveFailed`, `is not valid UTF-8; env delivery cannot carry binary data` | **uncovered** | ADR-0306 Contracts requeue this gate on NotFound only; ADR-0057 Scope leaves rotation out; a probe |
| A Secret a Lake's engine binds changes | The engine holds it in its environment, so it is replaced with the new value | within `runtime.supervisionPeriod` 10 s | the engine restarts | accepted | ADR-0249 Scope, #1195, `TestIssue1195_ConvergeReplacesAnEngineOfAnotherSpec`; no lane rotates it |
| A start whose keys do not open every stored Secret value | funcd does not start until `secrets.previous` names what `secrets.encryptionKeyFile` replaces. The quarantined values count too | none | `opens with neither secrets.encryptionKeyFile nor secrets.previous`, `that another key encrypted` | decided | #93, ADR-0380 Decision 3, `TestScenarioPreviousKeyLeftOutTooEarly` |
| `secrets.previous` names the key that `secrets.encryptionKeyFile` replaces | While calls go on, each stored value moves under the new key, its object unchanged; a hold or a full disk delays it | one pass, `resealConcurrency` 8 at once | `nothing needs the previous key` in the log, and again at each start until it is removed | decided | ADR-0380 Decision 4, `TestScenarioKeyReplacedWhileServing` |
| `secrets.previous.none` true, for a server's first key | The same from plaintext, and each Store loses `Encrypted=False`; an unsealed backup refuses the start meanwhile | none | `backup.encryption.none and secrets.previous.none are true` | decided | ADR-0380 Decision 1, `TestScenarioFirstKey`, `TestSecretsPreviousRules` |
| A value put in plaintext into funcd's files while `secrets.previous.none` is true | It is served as any other | until the key is removed | nothing reports it | accepted | ADR-0380 Risks accepted |
| A Store's value that does not open, during a change | It is never rewritten, and holds the change open until a workload writes or deletes its key, a Restore in place replaces its Store, or its quarantine expires | again each `resealRetry` 1 min | `do not open: each was changed or moved`, with its key, in the log | decided | ADR-0380 Decision 4, `TestReplacementWaitsForAValueThatDoesNotOpen` |
| What a value was before a change of the key | Old copies, under the old key or in plaintext, stay in the database files until Badger compacts them: a value that leaked must itself be replaced | months on a quiet server | nothing reports them | accepted | ADR-0380 Risks accepted |
| `ctx.secret.put`, `del` or `delete` | Sets or removes one entry of a bound Store, for its owner or a writer grant, in one write of the KV engine; every next read sees it | none | 204; 403 to others, 413 for a body over `maxSecretBytes` 1 MiB | decided | ADR-0379 Decisions 2 and 3, ADR-0328, `TestScenarioSecretOwnerWrites`, `TestScenarioSecretWriteRefused` |
| A workload's write to a config Secret | Refused, whatever a role grants | none | 403 `holds configuration, which only a person changes` | decided | ADR-0379 Decision 2, `TestScenarioConfigSecretRefusesAWrite` |
| A RolesAssignment grants `Secret Data Reader` or `Secret Data Writer` | The writer joins the Stores' writers; neither role lets a workload read a Secret it does not bind | none | the next write's answer | decided | ADR-0327 Decision 3, ADR-0379 Decision 2, `TestScenarioSecretWriterRole` |
| A person applies a Store again, or deploys its App | No entry changes, since a manifest holds none | none | the same values | decided | ADR-0379 Decision 1, `TestScenarioApplyKeepsEntries` |
| A changed `type`, `data` on a Store, or `owner` on a config Secret | Refused at apply | none | 400 `spec.type of an existing Secret never changes`, `spec.owner applies to type Store` | decided | ADR-0379 Decision 1, `TestSecretTypeNeverChanges`, `TestSecretTypes` |
| `type: Store` in the `secrets` of an App, a Function, a Job or a Workflow | funcd makes the Store; a Function or a Job owns the one it defines, unless `owner` names another | none | the Secret, with its `owner` | decided | ADR-0379 Decision 8, `TestRootsWriteTheStoresTheyDefine`, `TestMaterializeWritesTheStoresItDefines` |
| A Store on a server that stores to disk with no Secrets key | It takes no value, and each call on it fails, until the key is set and funcd restarts | none | `Pending`, `EncryptionKeyMissing`; 503 | decided | ADR-0379 Decision 5, `TestScenarioStoreWaitsForItsServer` |
| A Store with `kvstore.engine` memory, the default, on such a server | The same: a restart would lose its entries while it stays | none | `Pending`, `KVInMemory`; 503 | decided | ADR-0379 Decision 5, `TestScenarioStoreWaitsForItsServer` |
| `secrets.allowUnencryptedStores` true with no Secrets key | Stores take values and keep them in plaintext on disk | none | `Encrypted=False`, `UnencryptedAllowed`; `are NOT encrypted` logged at each start | decided | ADR-0379 Decision 5, `TestSecretStoreModeOfAConfig` |
| An entry whose stored value was changed or moved | Its read fails and names no value; the others go on | none | 500; `does not open: it was changed or moved` in the log | decided | ADR-0379 Decision 4, `TestSealerOpensOnlyItsOwn` |
| The names of a Store's entries | Readable on disk and in logs, so they must hold no secret | none | `key` in `secret put denied/failed` | accepted | ADR-0379 Decision 4 and Risks accepted |

<!-- generated values, do not edit: just behavior-values -->
<details>
<summary>Secrets: values</summary>

| Value | Default | From |
|---|---|---|
| `secrets.allowUnencryptedStores` | false | config |
| `secrets.encryptionKeyFile` | none | config |
| `secrets.previous.encryptionKeyFile` | none | config |
| `secrets.previous.none` | false | config |
| `resealConcurrency` | 8 | `internal/services/secret/replacement.go` |
| `resealHoldPoll` | 1s | `internal/services/secret/replacement.go` |
| `resealRetry` | 1m | `internal/services/secret/replacement.go` |

</details>
<!-- end of generated values -->
