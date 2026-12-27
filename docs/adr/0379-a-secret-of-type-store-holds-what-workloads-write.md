# ADR-0379: A Secret of type Store holds what workloads write

- **Status**: Implemented (2026-12-27), review passed in its second round
  ([report](../reviews/adr-0379-implementation-claude-opus-5-6.md)); Reviewing (2026-12-27); Accepted (2026-12-27), by the
  decider's delegation ("you'll self accept then ship"), after an independent judge passed it in its third
  round with no open finding; Proposed (2026-12-27)
- **Superseded in part by**: [ADR-0380](0380-the-operator-replaces-the-secrets-key-while-funcd-serves.md) (2026-12-27) —
  Decision 4 (while the operator replaces the key, a server also opens what the previous key, or none, left), Decision 5's
  start check (it reads the KV engine too), Decision 9 (the quarantine copies a value sealed again) and the temporary
  workaround (a server that began without a key can be given one)
- **Date**: 2026-12-27
- **Deciders**: green-0-rabbit
- **Tags**: secrets, kv, storage, encryption, backup, apps, shims
- **Realizes**: [FEAT-0008/F284](../feat/0008-feat-iam.md)
- **Supersedes (in part)**, with back-links at acceptance: [ADR-0327](0327-a-function-writes-the-secrets-it-owns.md)
  Decisions 1 to 3 (a config Secret has no writers and no owner: Decisions 1 and 2), 4 (a write is one KV write with no
  attempts and no 409; a missing Secret is 403: Decisions 3 and 6) and 7 (an apply erases no entry, and readiness asks
  more than `secret::read`: Decisions 1 and 11); [ADR-0321](0321-cedar-decides-each-secret-a-workload-reads.md) Decision
  4 (the dependency check also reads a Store's state: Decision 11); [ADR-0249](0249-ctx-secret-reads-from-funcd.md)
  Decisions 2 and 3 (a read may name one Secret, one that names none reads the config Secrets alone, and the start check
  reads no entry: Decisions 6 and 11); [ADR-0213](0213-app-config-and-secret-declarations.md) Decisions 6 and 8 and
  [ADR-0248](0248-stores-at-the-root.md) Decision 6 (a `secrets` entry may define a Store, `keys` may be empty, and a
  Store's keys are its entries: Decisions 8 and 11); [ADR-0222](0222-workload-backup-resources-and-catalog-scope.md)
  Decision 2 (a scope covers Stores: Decision 10); [ADR-0209](0209-kv-backup-on-the-common-format.md) Decision 1 (the KV
  holds Secret values now, so an unsealed KV backup follows ADR-0204's rule: Decision 5);
  [ADR-0356](0356-a-stacks-outputs-reach-its-readers-through-the-secret-its-job-owns.md) Decisions 1 and 8 (the outputs
  Secret is a Store, whose values no command prints: Decision 12);
  [ADR-0357](0357-an-app-never-waits-for-its-stacks-and-a-part-waits-for-their-outputs.md) Decision 2 (an App finds a
  Store's new entry at its next pass, with no watch: Decision 11)
- **Relates to**: [ADR-0022](0022-secrets-service.md) (the Secrets key) · [ADR-0073](0073-kv-bindings-and-subdomains.md)
  (the delete guard) · [ADR-0136](0136-roles-and-role-assignments.md) (writer roles) ·
  [ADR-0204](0204-backup-encryption-and-key-escrow.md) (fingerprints, escrow) ·
  [ADR-0288](0288-a-boot-reclaim-quarantines-data-no-object-names.md) (quarantine) ·
  [ADR-0292](0292-stores-get-a-quota-block-and-a-quota-framework.md) (quotas) ·
  [ADR-0311](0311-each-provider-backs-up-and-restores-its-own-member-kind.md) (backup members) · ADR-0380 (next: the
  Secrets key is replaced while funcd runs)

## Context & Need

An App that connects accounts for its people keeps one token or private key per connection. One Function creates it when
a person connects; another reads and renews it while the person is away. No store fits:

- **A Secret a Function writes** (ADR-0327) loses those keys when its manifest is applied again, is deleted with no
  check, and is in no namespace Backup. Each write rewrites the object: on v0.58.1 one put takes 0.5, 4.4 and 19.4 ms
  with 10, 1,000 and 5,000 keys, and of 20 puts at once 9 to 15 get a 409. A KVStore takes all 20, at 0.2 ms each
  (measured 2026-12-27 with `funcdctl dev --persist` on one Mac).
- **A KVStore** has the protections, but it stores plaintext, and the roles Reader, Contributor and Owner open its data
  (`internal/auth/cedar/roles_compile.go:55`), which by decision open no Secret (ADR-0321, ADR-0327 Decision 3).

**Purpose.** One place for the secrets that workloads create and change at run time, beside the config Secrets that
people write, protected and recovered as the other stores are.

## Scenarios

- `scenario: store-entry-round-trip` — *Given* App `hub` defines Store `connections`, owned by Function `connect` and
  bound by Function `sync`, *When* `connect` puts key `lea/drive/s42`, *Then* `sync`'s next `get("connections",
  "lea/drive/s42")` returns the value and `list("connections", "lea/")` names the key; `get("lea/drive/s42")`, which
  names no Secret, finds nothing; and the API's answer for `connections` holds no entry.
- `scenario: config-secret-refuses-a-write` — *Given* config Secret `bank-api` bound by `connect`, which also holds
  `Secret Data Writer` on the namespace, *When* `connect` puts a key into it, *Then* 403 says that only a person changes
  a config Secret; *When* a person applies it with an `owner`, or a Store with `data`, *Then* the apply is refused.
- `scenario: apply-keeps-entries` — *Given* `connections` holds entries, *When* its manifest is applied again or `hub`
  is deployed, *Then* every entry is unchanged.
- `scenario: missing-is-not-failed` — *When* `sync` reads a key that does not exist, *Then* it gets `undefined`
  (`None`); *When* the Secret is missing or its Store is `Pending`, *Then* the call fails.
- `scenario: values-are-sealed-on-disk` — *Given* storage on disk and a Secrets key, *When* an entry is written, *Then*
  no KV file and no KV backup holds its value; *When* funcd starts with another key or none, *Then* it refuses to start.
- `scenario: store-waits-for-its-server` — *Given* storage on disk, *Then* with no Secrets key a Store is `Pending`,
  `EncryptionKeyMissing`, and a put fails with that reason; with `secrets.allowUnencryptedStores: true` too it is
  `Ready` with `Encrypted=False`, and funcd warns at start; with `kvstore.engine: memory` it is `Pending`, `KVInMemory`.
- `scenario: store-delete-refused` — *When* a person deletes a Store that a workload binds, or that holds entries,
  *Then* 409 names the binding or the entries.
- `scenario: store-restores-elsewhere` — *Given* a BackupSchedule that covers a SQLDatabase and a Store, *When* its
  Backup is restored on a platform with another Secrets key, with one recipient's identity, *Then* the entries are
  readable there, sealed under that key.
- `scenario: app-waits-for-an-entry` — *Given* App `hub` defines Store `outputs` with `keys: [FRP_TOKEN]`, owned by its
  Job `stack`, and a part whose add-on object lists `FRP_TOKEN` in `secretKeys`, *When* a run puts it, *Then* the part
  is written; *When* a later run changes it, *Then* the engine is replaced; both within `runtime.supervisionPeriod`.
- `scenario: dev-keeps-entries` — *When* `funcdctl dev --persist` restarts, *Then* the entries are still readable, and
  no file it keeps holds a value.

## Scope

**In**: the type and who writes it; where entries live and how they are sealed; states; reads that name a Secret; Stores
at the root of an App, a Function, a Job or a Workflow; delete, quarantine, quota, Backup and Restore; the move of
today's four writers; dev.
**Out**: replacing the Secrets key, and giving one to a server whose Secrets were stored without one (ADR-0380);
conditional writes, expiry and versions of an entry; an entry read or written by a person; encryption of other stores;
Secrets on worker nodes (FEAT-0002/F249, #1486); a KMS.

## Constraints & Decision drivers

- Decided by the decider, 2026-12-27: Decisions 1, 2 and 5, protection and recovery as the other stores, and
  Alternatives A, D and F.
- The first App that needs it: one entry per sign-in, names up to 70 characters with `/`, values up to 6 KB; it starts
  with an empty Store, lists by prefix, and must tell a missing entry from a failed read.
- One mechanism per job: the KV engine already guards, quarantines, exports, loads and measures a prefix.

## Alternatives considered

| Option | For | Against | Verdict |
|---|---|---|---|
| A. A KVStore with `encrypted: true` | least work; `ctx.kv` has every method | Reader, Contributor and Owner cover KV data; secrets in two kinds; engines and waiting Apps cannot read it, so a Job still writes a Secret | Rejected (the decider) |
| B. Entries in the Secret object, kept by an apply | the metastore encrypts it today | each put rewrites every entry, 9 to 15 of 20 at once refused; guard, quota and backup written anew | Rejected |
| C. One metastore record per entry | encrypted and durable today | an internal kind; a second copy of KV's quarantine, export, load and quota | Rejected |
| D. A new kind `SecretStore` | one schema per role | one more kind in every binding, root, role scope and reader | Rejected (the decider wants one kind for secrets) |
| E. Badger's own encryption (`WithEncryptionKey`) | names sealed too; a new key rewrites only its key registry | the whole KV database or nothing; an export or an unsealed KV backup carries plaintext; a second way to seal secrets beside `aesgcm` | Rejected |
| F. `compareAndSet`, `putIfAbsent`, `delIf`, a TTL | a late renewal cannot overwrite | one entry per sign-in needs no condition, and a claim must come before the provider's call, so in KV (ADR-0320); Azure Key Vault's API has none | Rejected (the decider); additive later |
| G. `get(name)` also searches Stores | one call for all | loads every person's entry, and a free name can hide a config key | Rejected |

## Decision

1. **Two types.** `Secret.spec.type` is `Opaque`, the default, or `Store` (NEW), and never changes on an existing
   Secret. An `Opaque` Secret is **config**: it holds `data`, takes no `owner`, and only a person or the platform's own
   controllers write it; an `owner` stored on one before this release is ignored. A `Store` takes `owner` and `quota`
   (NEW) and refuses `data`, so no apply sets or erases an entry.
2. **Who writes.** `put` and `delete` change a Store only, for its owner, a Function or a Job, and for the principals a
   writer role names (ADR-0327 Decisions 1 and 3, ADR-0351). A config Secret has no writers, whatever a role grants:
   403, `secrets.config-read-only` (NEW).
3. **Entries live in the KV engine**, one record each, at `.secret/<namespace>/<name>/<entry>` (NEW). The first segment
   is no DNS label, as `.quarantine/`, so no KVStore holds or reclaims it, and `ctx.kv`, whose keys start with the
   caller's namespace, cannot reach it. A put is one KV write, and every later read sees it.
4. **Sealing.** A value on disk is `0x01`, the key's fingerprint (8 bytes, ADR-0204's), then its `aesgcm.Seal` under
   `secrets.encryptionKeyFile` with the record's key as additional data, so a value moved to another key does not open.
   That adds 37 bytes. The fingerprint lets ADR-0380 replace the Secrets key while values under both exist. A server
   with a Secrets key opens sealed values only. A value that does not open fails its read, 500. The names of keys are
   not sealed.
5. **When a Store takes values.** While it is `Pending`, each call on it answers 503 with its
   reason, `secrets.store-not-ready` (NEW); the server's configuration decides this, not the phase stored on the object.

   | `storage.mode` | `kvstore.engine` | Secrets key | `secrets.allowUnencryptedStores` (NEW) | A Store |
   |---|---|---|---|---|
   | memory | any | any | any | `Ready`; nothing reaches a disk |
   | file | memory | any | any | `Pending`, `KVInMemory` (NEW) |
   | file | badger | set | any | `Ready`, sealed |
   | file | badger | not set | true | `Ready`, stored plain after `0x00`, condition `Encrypted=False` (NEW), a warning at start |
   | file | badger | not set | false | `Pending`, `EncryptionKeyMissing` (NEW) |

   The opt-in is server configuration only. While values may be plain, by the opt-in or by a record under `.secret/` or
   `.quarantine.secret/` on a server with no Secrets key, a KV backup with `encryption.none` is refused at start, as
   `backup.encryption.none` is with no key (`internal/platform/config/backup.go:166`): it would carry Secret values in
   plaintext. A Store is a Secret of the metastore, so #93's start check already refuses a changed or a missing key. The
   KV probe degrades a Store, and a call on a degraded one gets the KV engine's own error, as for a KVStore (ADR-0215).
6. **Reads name the Store.** `get(binding, key)` and `list(binding, prefix)` (NEW) read one bound Secret of either type,
   one record or one prefix. A call that names none reads the config Secrets, as today; a config Secret's `FUNCD_` key
   reads as missing either way (ADR-0092). `secret::read` decides each (ADR-0321). On every secret route, 404 means only
   that the key does not exist: a missing Secret and a missing caller, 404 today, are 403, as KV's are
   (`internal/kvstore/causes.go`).
7. **Keys, values, limits.** A Store's key follows KV's key rule and is opaque, `/` included. A value is text, as a
   config Secret's. `quota` is a KVStore's (ADR-0292). The API and `funcdctl` show a Store's spec and status. A log line
   may name a key, never its value.
8. **At a root.** A `secrets` entry with `type: Store` defines the Store. It is written with the root's other stores,
   with the marker, the ownership and the `deletion` of a `kv` entry (ADR-0248 Decisions 3 and 4), so it never stops the
   pass. An omitted `owner` is the Function or the Job whose root it is, a Workflow's names a step, and an App names it.
   It takes `keys` only in an App, for a Store that one of the App's Jobs owns: while it does not exist yet or lacks one
   of them, the parts that name it wait (ADR-0357 Decision 2). Elsewhere `keys` on it are refused, since the Store
   starts empty. Without `type` the entry declares an existing Secret, as today, and `keys` may be empty: then only the
   Secret must exist. A Lake's root declares only.
9. **Protected as a KVStore.** A delete is refused while a Function, a Job, a Lake or an add-on object binds the Store
   or while it holds entries (ADR-0073); an API write to a Store that a live App or workload defines is refused
   (ADR-0248 Decision 3). Data that a crash orphans, an `Opaque` Secret of that name counting as no Store, goes to
   `.quarantine.secret/` (NEW), and `funcdctl quarantine return secret` (NEW) brings it back (ADR-0288). A namespace
   hold applies as to a KVStore (ADR-0290).
10. **Backed up as a KVStore.** The member kind `Secret` (ADR-0311) covers Stores only: named in a scope's `secrets`
    (NEW), or through its App or resource group. A config Secret, named there or as a Restore's destination, is
    `MemberNotFound`. The member is `secret/<name>/` (NEW), with a KVStore's record framing and each value opened,
    inside the copy sealed to the schedule's recipients, so any one identity restores it on any server, which seals it
    under its own key. A Backup copies a `Pending` Store too, since it holds no value or plain ones; a read that fails
    fails the Backup. A Restore into a Store that takes no value fails before it writes, naming the Store's reason. The
    format number stays. The platform's KV backup carries the records as stored; a host restore needs the escrowed
    Secrets key.
11. **Other readers.** Each declared key is looked up among a Store's entries. What loads whole Secrets, an engine of a
    Lake or of an add-on object and the credentials of a BackupSchedule or a Restore, takes from a Store the keys named
    like an environment variable, of which `secretKeys` still picks. While such a Store is `Pending` or its read fails
    in the KV engine, an engine that runs keeps its environment, one that does not run yet waits with
    `BindingResolveFailed`, and the next pass comes by itself; a missing Store or a forbidden read still stops the
    engine, as today. A Function's start check asks only that the Store exists and may be read, and its dependency check
    counts a Store that is not `Ready` as it does a SQLDatabase. An OIDCProvider, an OIDCClient and an Identity use
    config Secrets only: a Store lacks each key they look for. A written key changes no object, so no watch fires: an
    engine finds it at its next pass, and an App whose part waits for one passes again after
    `runtime.supervisionPeriod`.
12. **Today's writers move** to Stores: InfraStack's outputs, `frp-bunny`, and the two `secret-writer` examples.
    `funcdctl infra outputs` names each output and prints a plain one's value from the Job's last succeeded run, which
    `job.retention` (720 h) removes; after that it prints the name alone.
13. **Dev.** `funcdctl dev` needs no key. With `--persist` it writes 32 random bytes once to `<persist-to>/secrets.key`,
    mode 0600, and seals Stores with them. A defined Store takes no value from the environment.

## Design model

None. A put is one KV write after its decision, as a KVStore's, and the quarantine's moves are the ones
`docs/design/storage/quarantine.fizz` checks, under another root. `docs/design/secret/key-write.fizz` models the
conditional update that Decision 3 removes, so it goes with that code, and ADR-0327's links to it lead to its last
version in git. The comments of `docs/design/app/stack-rollout.fizz` (a pass comes from the period, not from the
Secret's watch) and `docs/design/job/stack-outputs.fizz` (a write is one KV write) follow; both models hold. ADR-0380's
key replacement gets a model.

## Behavior rows

- **secrets**: changed: `ctx.secret.put` and `del` (Stores only, no 409), a missing Secret (403), a person's apply of a
  Secret a workload wrote (changes no entry); new: a write to a config Secret, a named read, a Store not `Ready` with
  its two reasons, the unencrypted opt-in, a changed `type`.
- **workers**: a Function whose bound Store is not `Ready` is `DependencyNotReady`. **services**: the refused delete and
  the quarantine name Stores; an engine whose Store cannot be read. **disaster-recovery**: a Backup copies Stores and no
  config Secret, a Restore into a Store that takes no value, and the refused start of an unsealed KV backup. **limits**:
  a Store's quota. **security**: a role gives no write on a config Secret. **apps**: a Store as a part, and a part that
  waits for its key. **addons**: a changed key replaces the engine at its next pass. **funcdctl-dev**: the key file that
  `--persist` keeps.

## Temporary workarounds

- A server whose Secrets were stored without a key cannot be given one (#93's check refuses the start), so there a Store
  runs only with the opt-in. Exit: ADR-0380.

## Contracts

```go
// api/types/v1alpha1
const SecretTypeStore SecretType = "Store" // NEW

type SecretSpec struct {
	Type  SecretType        `json:"type,omitempty"` // Opaque (default) or Store; immutable
	Data  map[string][]byte `json:"data,omitempty"` // Opaque only
	Owner WorkloadRef       `json:"owner,omitzero"` // Store only
	Quota KVStoreQuota      `json:"quota,omitzero"` // NEW, Store only
}

type Secret struct {
	TypeMeta   `json:",inline"`
	ObjectMeta `json:"metadata"`
	Spec       SecretSpec   `json:"spec"`
	Status     SecretStatus `json:"status,omitzero"` // NEW: a Store's; a config Secret has none
}

type SecretStatus struct { // NEW
	Status `json:",inline"`
}

type SecretDeclaration struct { // at every root, as today
	Name        ObjectName     `json:"name"`
	Description string         `json:"description,omitempty"`
	Keys        []string       `json:"keys,omitempty"`     // may be empty (was: at least one); with Store, see Decision 8
	Type        SecretType     `json:"type,omitempty"`     // NEW: Store defines the Secret; else it is declared
	Owner       WorkloadRef    `json:"owner,omitzero"`     // NEW, with Store
	Deletion    DeletionPolicy `json:"deletion,omitempty"` // NEW, with Store: retain (default) or delete
	Quota       KVStoreQuota   `json:"quota,omitzero"`     // NEW, with Store
}

// internal/services/secret — NEW. Mode is how Stores keep values on this server, one per row of Decision 5.
type Mode int

const (
	ModeNoKey      Mode = iota // Pending, EncryptionKeyMissing
	ModeKVInMemory             // Pending, KVInMemory
	ModeSealed                 // needs the 32-byte key
	ModePlain                  // Encrypted=False
	ModeMemory                 // funcd.InMemory() sets it
)

// Entries is the Stores' data over the KV driver. An absent key is found false, never an error.
type Entries interface {
	Get(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string) (value []byte, found bool, err error)
	List(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, prefix string) ([]string, error)
	Put(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string, value []byte) error
	Delete(ctx context.Context, ns v1.NamespaceName, store v1.ObjectName, key string) error
}

// pkg/funcd — NEW. Without it a Store is Pending, EncryptionKeyMissing. key is set with ModeSealed only.
func WithSecretStores(mode secretsvc.Mode, key []byte) Option

// internal/workernode/local: Secrets gains
GetFrom(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, binding, key string) (value string, found bool, err error)
ListFrom(ctx context.Context, ns v1.NamespaceName, fn v1.WorkloadRef, binding, prefix string) ([]string, error)
```

| Local API | Answer |
|---|---|
| `GET /secret/{binding}/{key...}` (NEW) | 200 `{"value"}`; 404 no such key; 403 not bound, missing or forbidden; 503 `secrets.store-not-ready` |
| `GET /secret?binding=<name>&prefix=<p>` (NEW) | 200 `{"keys"}`, sorted; 403 and 503 as above |
| `PUT`, `DELETE /secret/{binding}/{key...}` | 204; 403 as above or `secrets.config-read-only`; 503 as above; 413 and a quota's refusal as KV's; 400 a value that is not text |
| `GET /secret`, `GET /secret/{key}` | as today, over the config Secrets |

```ts
get(key: string): Promise<string | undefined>;
get(binding: string, key: string): Promise<string | undefined>; // NEW: undefined only when there is no such key
list(): Promise<string[]>;
list(binding: string, prefix?: string): Promise<string[]>;      // NEW
put(binding: string, key: string, value: string): Promise<void>;
del(binding: string, key: string): Promise<void>;
```

An argument that is no string throws. Python has the same calls, `get` and `list` with `@overload`, and `delete`.

```yaml
kind: App
spec:
  secrets:
    - name: connections
      type: Store
      deletion: retain
      owner:
        kind: Function
        name: connect
    - name: outputs
      type: Store
      keys:
        - FRP_TOKEN
      owner:
        kind: Job
        name: stack
```

| Consumes | Exposes |
|---|---|
| `kvstore.KV`, `Usager`, `PrefixManager`, `SnapshotPrefix`, `KVLoader`; `aesgcm.Seal` and `Open`; `envelope.Fingerprint`; `secrets.encryptionKeyFile`, `secrets.allowUnencryptedStores` (`FUNCD_SECRETS_ALLOW_UNENCRYPTED_STORES`), `kvstore.engine`, `storage.mode` | the Store type, its status and conditions; the routes above; the backup member kind `Secret`; `quarantine return secret` |

No new dependency.

## Implementation plan

1. **Shims**: funcd-typescript and funcd-python add the named reads and move `examples/secret-writer` to a Store, tested
   against their fake local API; both release, then funcd pins them with `go get` (ADR-0141).
2. **funcd**: `api/types/v1alpha1/{secret,app,rootentries,backup}.go`; `internal/services/secret/{entries,reconcile}.go`
   (NEW) and `secret.go` (the read-modify-write goes); `internal/services/kv/{reconcile,quarantine}.go` (the reclaim and
   the quarantine take a kind and its roots); `internal/secrets/{secrets,causes}.go`;
   `internal/workernode/local/{secret,local}.go`; `internal/auth/cedar/capabilities.go` (`writers` for a Store only);
   `internal/controlplane/admission/secret.go` (NEW: the type, the delete guard);
   `internal/{ownedstore,app,function,workflow,gc}`; `internal/backup/workload/secrets.go` (NEW);
   `pkg/funcd/binding_providers.go` (the secrets provider's reclaim, quota, admission and backup hooks);
   `internal/platform/config`; `cmd/funcd`; `cmd/funcdctl`.
3. **Writers**, once funcd is released: `infrastack` in funcd-addons and `frp-bunny` in funcd-functions.
4. **Docs**: the guide's Secrets, App, backup and security pages, `examples/funcdconfig.yaml`, the blueprint, the rows
   above.

**Tests**: one `TestScenario…` per scenario, in `pkg/funcd` or beside its package; `Entries` over the memory and Badger
drivers (a moved value, another Secrets key, a changed byte); each row of Decision 5 and the refused KV backup; each
reader of Decision 11 given a Store, and an engine that keeps running while its Store cannot be read.
**Lane**: `secret-writer` on containerd: a put, `systemctl restart funcd`, the entry reads back, and no file under the
KV directory holds its value. **Done**: `scripts/agent/gate.sh` and the lane pass, and each scenario has its test.

## Review checklist

- [ ] An apply of a Store changes no entry, and no manifest, API answer, event or status carries one.
- [ ] A workload's write to a config Secret is 403 with every role; `owner` on one, `data` on a Store and a changed
      `type` are refused.
- [ ] Each row of Decision 5 has a test; no value is written plain without the opt-in, and none leaves in an unsealed KV
      backup.
- [ ] A value is sealed with its record's key as additional data and opens nowhere else.
- [ ] A secret route answers 404 only for a missing key; reads that name no Secret open no Store.
- [ ] A defined Store never stops the pass that creates it, and `keys` on one are refused but where Decision 8 allows
      them.
- [ ] The guard, quarantine, quota, export and load are KV's code, given a kind and its roots, not copies.
- [ ] A config Secret is in no namespace Backup; a Store restores under another Secrets key.
- [ ] `key-write.fizz` and its diagram are gone; ADR-0327's tests are changed, not deleted, where the behavior stays.

## Consequences

- **Positive**: a put costs the same at any size, and an apply, a deploy or a delete no longer loses what a workload
  wrote.
- **Negative**: breaking for a workload that writes an `Opaque` Secret, four examples today, and for a handler that took
  a missing Secret for a missing key. The KV engine a Store needs on disk is not the default. After a host loss an entry
  needs the metastore's restore, KV's and the Secrets key.
- **Risks accepted**: the names of keys are readable on disk and in logs, so they must hold no secret; whoever may
  deploy a Function in the namespace may bind a Store and read it unless a Policy forbids it, as for a config Secret,
  and whoever may write a BackupSchedule copies it to recipients of their choice, which no Policy sees (ADR-0222
  Decision 10); a deleted entry is gone but for a backup, and a put that races the delete of its Store can leave a
  record until the next start, both as in KV.

## Open questions

- Replacing the Secrets key, for config Secrets and entries, while funcd serves: ADR-0380.

## References

- #1654 (this feature); board card "A Secret that works as a store, for the secrets that Functions create"; #1432
  (Functions write Secrets), #93 (a changed key), #1486 (Secrets on worker nodes).
- Azure Key Vault REST API 2026-04-01, `Azure/azure-rest-api-specs`, `Secrets/stable/2026-04-01/secrets.json`; Badger
  v4.9.6 `options.go:624` (both read 2026-12-27).
