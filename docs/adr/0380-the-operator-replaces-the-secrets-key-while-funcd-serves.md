# ADR-0380: The operator replaces the Secrets key while funcd serves

- **Status**: Implemented (2026-12-27), review passed in its second round
  ([report](../reviews/adr-0380-implementation-claude-opus-5-6.md)); Reviewing (2026-12-27); Accepted (2026-12-27), by the decider's delegation ("self accept till release"), after an independent judge
  passed it in its second round with no Blocker or Major, its three Minors then folded; Proposed (2026-12-27)
- **Date**: 2026-12-27
- **Deciders**: green-0-rabbit
- **Tags**: secrets, encryption, keys, backup, disaster-recovery, operations
- **Realizes**: [FEAT-0008/F285](../feat/0008-feat-iam.md)
- **Supersedes (in part)**, with back-links at acceptance:
  [ADR-0379](0379-a-secret-of-type-store-holds-what-workloads-write.md) Decision 4 (a server with a key also opens what
  the previous key, or none, left: Decision 2), Decision 5's start check (it reads the KV engine too: Decision 3),
  Decision 9 (the quarantine copies a Store's value sealed again: Decision 5) and its temporary workaround (a first key
  can be given: Decision 1);
  [ADR-0204](0204-backup-encryption-and-key-escrow.md) Decision 3 (the manifest names the previous key: Decision 6),
  Decision 5's Secrets-key rule (a restore takes each named key as the current or the previous one: Decision 7) and
  Decision 6's Secrets-key row (Decisions 1 and 8); [ADR-0209](0209-kv-backup-on-the-common-format.md) Decision 4 (the
  KV manifest names the Secrets keys: Decision 6)
- **Relates to**: [ADR-0022](0022-secrets-service.md) (the one platform key, whose rotation it deferred) ·
  [ADR-0006](0006-store-database-layer-port.md) (the `Encryptor` seam) ·
  [ADR-0206](0206-restore-and-held-boot.md) (restore, and what waits under a hold) ·
  [ADR-0288](0288-a-boot-reclaim-quarantines-data-no-object-names.md) (the quarantine) ·
  [ADR-0296](0296-the-data-filesystem-keeps-a-free-space-floor.md) (the free-space floor) ·
  [ADR-0320](0320-kv-conditional-writes-and-expiring-keys.md) (the conditional write)

## Context & Need

`secrets.encryptionKeyFile` names one key. It seals each config Secret in the metastore (ADR-0022) and each value of a
Store in the KV engine (ADR-0379). It can never change: a start with another key, or with a first key on a server that
stored its Secrets without one, is refused, since what is stored would not open (#93). So a leaked key stays in use, and
a server that began without a key can run Stores in plaintext only.

**Purpose.** Let the operator give the server another key, or its first one, while workloads go on reading and writing.

## Scenarios

- `scenario: key-replaced-while-serving` — *Given* config Secret `bank-api`, Store `connections` and a quarantined Store,
  all under key K1, *When* funcd starts with K2 as its key and K1 as the previous one, *Then* every read and write
  answers as before, no object gets a new `resourceVersion` and no worker or engine is replaced for it; *When* funcd has
  logged that nothing needs the previous key and starts without it, *Then* every value still opens.
- `scenario: first-key` — *Given* config Secrets and Stores kept in plaintext, *When* funcd starts with key K and
  `secrets.previous.none: true`, *Then* the same holds, and the Stores lose their `Encrypted=False` condition.
- `scenario: write-during-the-change` — *Given* a value that the pass has read and not yet written, *When* a workload puts
  or deletes that key, *Then* the workload's write stands.
- `scenario: stopped-half-way` — *When* funcd is killed during the change and starts again with the same configuration,
  *Then* every value opens, and the change ends.
- `scenario: previous-key-left-out-too-early` — *When* funcd starts without the previous key while a value still needs it,
  *Then* it refuses to start and names what is missing; *When* the key is back, *Then* the change goes on.
- `scenario: backup-names-both-keys` — *Given* a platform generation and a KV base written during the change, *When* they
  are restored with one of the two keys missing, *Then* the restore is refused and names it; one written after the
  change names the new key alone.
- `scenario: old-backup-under-the-new-key` — *Given* a generation from before the change, *When* it is restored on a
  server whose key is K2 and whose previous key is K1, *Then* it loads, and the change runs once the hold is released.
- `scenario: no-plaintext-in-a-later-backup` — *Given* a change from no key that ended, *When* an unsealed KV backup runs,
  *Then* it holds no Secret value in plaintext; *When* `secrets.previous.none` and an unsealed backup are configured
  together, *Then* funcd refuses to start.

## Scope

**In**: the configuration; opening under two keys; the start check; the pass; the backups and restores that meet two
keys; when the old key may go.
**Out**: another way to hold the key (a KMS, a key per namespace); a change back to no key; loading any configuration
without a restart; the backup recipients, the S3 master secret and the session keys, each with its own rules; erasing
old copies from the database files (Risks); `funcdctl dev`, which makes its own key.

## Constraints & Decision drivers

- Decided by the decider, 2026-12-27: the change happens while funcd runs, not on a stopped one; the configuration names
  the new key and the old one; funcd seals again in the background and says when the old key is no longer needed; the same
  way gives a first key.
- The configuration is read once, at a start (ADR-0204, Q13). Keys are files that it names; funcd holds none itself.
- Measured 2026-12-27 on one Mac, on the KV engine's own settings: reading the frame of 100,000 values takes 42 ms;
  conditional rewrites run at 6,600, 57,000 and 104,000 a second with 1, 8 and 64 at once, and another write meanwhile
  takes 77, 129 and 565 µs on average.
- After a rewrite, a full KV export still carried 10 of 10 old values, and none once the write had Badger's discard mark.

## Alternatives considered

| Option | For | Against | Verdict |
|---|---|---|---|
| A. Seal everything again at the start, before serving | no race, no pass, no second state | the platform is down for as long as the data needs | Rejected (the decider) |
| B. A data key kept in the metastore, wrapped by the configured one | a new key is one write | after a leak the data key must change too, so every value is sealed again anyway; one more secret in each backup | Rejected |
| C. A fingerprint in front of each config Secret, as a Store's value has | a reader knows the key at once | an older funcd cannot read it; without it a reader tries at most two keys | Rejected |
| D. A list of previous keys | a third key before the second is in place | the first change ends in seconds; the start check names what is missing | Rejected; additive later |
| E. A stored mark that the change ended, in place of the check of each value | a start reads one record | the metastore and the KV engine are restored apart, and the mark would then lie | Rejected |
| F. Plaintext accepted whenever it is met | no key for it | a server with a key would serve a value that someone planted in its files | Rejected |
| G. A signal or an API call that loads the new key | no restart | no configuration loads that way; the restart is the one that any change of it takes | Rejected |
| H. A status route and command for the change | visible without the log | a too early removal is refused at the start, so nobody has to know in advance | Rejected; additive later |
| I. The change ends without a value that does not open | one damaged value does not hold it | without the previous key a start cannot tell it from a value whose key is missing, so it would refuse | Rejected |

## Decision

1. **The configuration names both.** `secrets.encryptionKeyFile` is the current key. While a change lasts,
   `secrets.previous` (NEW) says what sealed the values before it:

   | Key | Meaning | Default |
   |---|---|---|
   | `secrets.previous.encryptionKeyFile` | the file of the previous key, 32 bytes | none |
   | `secrets.previous.none` | the server had no key: stored values may be in plaintext | `false` |

   A start refuses, naming the key: either one without `secrets.encryptionKeyFile`; both; a previous key that equals the
   current one; `previous.none` with an unsealed backup, `backup.encryption.none` or the KV backup's, which would carry
   plaintext. The operator writes the new key, copies it to the escrow (ADR-0204), sets both, restarts, and takes
   `secrets.previous` out again once Decision 4 says so. Swapping the two files turns a change between two keys back, at
   any time.
2. **Both open, one seals.** Every write seals under the current key. A Store's value names its key by fingerprint. A
   config Secret names none, so funcd tries the current key, then the previous one: AES-GCM opens under the right one
   only. With `previous.none`, a config Secret that the current key does not open and that is a JSON object is read as it
   is, and so is a Store's value kept in plaintext. Without it, a server with a key still opens sealed values only.
3. **The start check covers both engines.** #93's check opens each config Secret, now with both keys, and refuses the start
   while one opens with neither. A new one reads the frame of each Store's value, under `.secret/` and in the
   quarantine's `…/data/`, since the KV engine is restored on its own. A frame that names a key the configuration does
   not, or plaintext with neither `previous.none` nor a keyless server, refuses the start, naming the fingerprint and what
   to set.
4. **A pass seals the rest again.** Once funcd serves and is not held, and while `secrets.previous` is set, a pass goes once
   through every stored value and seals again each one that is not under the current key:
   - A config Secret: read and write in one transaction of the metastore. The object, its `resourceVersion` and the
     store's revision stay, and no event is sent, so nothing reconciles.
   - A Store's value, quarantined or not, where the server seals Stores on disk: a read, then a write that holds only if
     the value is still that one (ADR-0320). A workload's write in between is already under the current key. 8 run at once
     (NEW: `resealConcurrency`), against no quota; the pass waits while the free-space floor refuses writes.

   A pass that meets an error logs it, goes on with the other values, and begins again after 1 minute (NEW:
   `resealRetry`). When a pass ends with none, funcd logs how many values it sealed again, that nothing needs the previous
   key, and what to do. A start that finds nothing to seal again logs the same. No progress is stored: a stop or a crash
   costs the next start a new pass.

   A Store's value that names the previous key and does not open under it was changed or moved by another hand (ADR-0379
   Decision 4). funcd never rewrites what it cannot open: the log names its key, and the change ends once a workload
   writes or deletes that key, a Restore in place replaces the Store, its owner's deletion takes the Store with it, or its
   quarantine expires. A value whose frame names no key, empty, cut short or unknown, needs none: the start check and the
   pass leave it, and its read fails, as today.
5. **Nothing old is written again.** The pass goes through its list once, so no write may add a value under the previous
   key behind it. The quarantine therefore copies a Store's value sealed again under the current key, both ways, in place
   of its bytes; one that does not open moves as it is. A namespace Restore seals under the current key already (ADR-0379
   Decision 10). Each write of a Store's value also marks the versions before it as discarded, since a KV export carries
   every version since its cursor.
6. **A backup names the keys it needs.** A platform generation's manifest gains `previousSecretsKey` (NEW): the previous
   key's fingerprint, or `none`, when the change had not ended as the generation began. A KV base or segment gains
   `secretsKey` and `previousSecretsKey` (NEW), by the same rule. The change is one object, `Replacement`, which funcd
   builds from the configuration before the backups; each asks it before its read begins. `funcd upgrade`'s generation,
   written with funcd stopped, names the previous key whenever it is configured. `funcdctl backup verify --escrow` looks
   for both.
7. **A restore needs each named key, in either place.** `restore run` goes on when each key that the generation names is
   the configured current or previous one. `none`, or a generation that names no key, needs `previous.none` or a server
   without a key. `restore kv` does the same for the keys that the point's own manifest names; one that names none, from
   before this release or from a server without a key, restores as today, and the start check answers for it. A refusal
   comes before the load, with the fingerprint and the escrow file that has it. So a backup from before a change restores
   under the new key. One from within a change names two, and restores under those two: let that change end, then go on to
   a newer key. `restore inspect` takes `--secrets-key` once per key that the generation names.
8. **When the old key may go.** The server needs it no more once Decision 4 said so. The escrow keeps it while a retained
   generation or KV point names it: `funcd restore list` gains the column `SECRETS KEY` (NEW). A namespace Backup never
   needs it (ADR-0379 Decision 10).

## Design model

- **Spec**: [`docs/design/secret/key-replacement.fizz`](../design/secret/key-replacement.fizz) · state machine
  [`key-replacement.md`](../design/secret/key-replacement.md)
- **Assertions**:

  | Assertion | Kind | Protects | Oracle test |
  |---|---|---|---|
  | `ServedValuesOpen` | always | `previous-key-left-out-too-early`, `key-replaced-while-serving` | `TestScenarioPreviousKeyLeftOutTooEarly` |
  | `NoWriteLost` | always | `write-during-the-change` | `TestScenarioWriteDuringTheChange` |
  | `SaidIsTrue` | always | `key-replaced-while-serving`, Decision 5 | `TestQuarantineCopiesUnderTheCurrentKey` |
  | `BackupNamesItsKeys` | always | `backup-names-both-keys` | `TestScenarioBackupNamesBothKeys` |
  | `ChangeEnds` | eventually always | `stopped-half-way` | `TestScenarioStoppedHalfWay` |

- **Bounds**: one config Secret, one entry that a workload writes, one that leaves the quarantine; one put, delete, return
  or backup per run; one crash and one edit of the configuration; 28 actions, the whole space.
- **Faults**: a crash or a stop at any step; a configuration that leaves out a key too early, or steps back.
- **Environment**: a write of either engine is atomic and durable once it answers; the key files stay readable.
- **Mutants**: a rewrite without its condition fails `NoWriteLost`; no start check fails `ServedValuesOpen`; the
  quarantine's raw copy, a pass that skips the quarantine and a put under the previous key fail `SaidIsTrue`; a backup that
  names the current key alone, or names its keys after its read, fails `BackupNamesItsKeys`.
- **Result**: pass, 5,163 states, 2.9 s, FizzBee v0.5.4; wider (two of the put, delete, return and backup per run): pass,
  37,563 states, 21 s.
- **Left to tests**: the versions that Badger keeps (`TestScenarioNoPlaintextInALaterBackup`); that a rewrite of a config
  Secret sends no event (`TestResealChangesNoObject`); a value that does not open, which holds the change until it is
  written again or deleted (`TestReplacementWaitsForAValueThatDoesNotOpen`).

## Behavior rows

- **secrets**: changed: a key that does not match what is stored (both engines, and the way out); new: the key is
  replaced, a first key, `secrets.previous` left out too early, old copies in the database files.
- **disaster-recovery**: new: a backup taken during a change, a restore under the new key, how long the escrow keeps the
  old one.

## Temporary workarounds

None.

## Contracts

```go
// internal/platform/config: Secrets gains
Previous struct {
	EncryptionKeyFile string `json:"encryptionKeyFile,omitempty" env:"FUNCD_SECRETS_PREVIOUS_ENCRYPTION_KEY_FILE"`
	None              bool   `json:"none,omitempty" env:"FUNCD_SECRETS_PREVIOUS_NONE"`
} `json:"previous,omitempty"`

// internal/secrets/aesgcm
// Keys are a server's Secrets keys: Current seals; Previous, or plaintext with PreviousNone, still opens.
type Keys struct {
	Current, Previous []byte
	PreviousNone      bool
}

func (k Keys) Replacing() bool                  // Previous or PreviousNone is set
func (k Keys) Check(op string) error            // fault.Invalid for Decision 1's rules on keys
func NewKeyring(k Keys) (store.Resealer, error) // of checked keys

// internal/store
// Resealer is an Encryptor that also opens what it no longer seals. Reseal is data under the current key, and false
// when it already is.
type Resealer interface {
	Encryptor
	Reseal(ctx context.Context, data []byte) (out []byte, changed bool, err error)
}

// KeyReplacer is a capability of New's Store beyond the port: it seals again each record of kind that its Resealer
// changes, one transaction each, with no new revision and no event, and returns how many. A record that does not open is
// in the error, and the others go on.
type KeyReplacer interface {
	Reseal(ctx context.Context, kind v1.Kind) (int, error)
}

// internal/kvstore: Write gains
DropOlder bool // no export and no compaction keeps the versions before this one

// internal/services/kv: Space gains
Copy func(record string, stored []byte) ([]byte, error) // a quarantined value under its store's record; nil keeps the bytes

// internal/services/secret
func NewSealer(mode Mode, keys aesgcm.Keys) (Sealer, error) // keys are used with ModeSealed only
func (s Sealer) Reseal(record string, stored []byte) (out []byte, changed bool, err error)
func CheckKeys(ctx context.Context, kv kvstore.KV, keys aesgcm.Keys) error // Decision 3 for the KV engine

// Replacement is the change that keys describe. cmd/funcd builds it before the backups; its state is in memory.
func NewReplacement(keys aesgcm.Keys) *Replacement
func (r *Replacement) Pending() bool // from the start until a pass ended with no error; false when keys describe none

type ReplacementDeps struct {
	Metastore store.KeyReplacer
	KV        kvstore.KV // with kvstore.Conditional
	Stores    Sealer     // the KV engine is left out when it does not seal
	Floor     Floor      // ADR-0296; nil never refuses
	Hold      hold.Gate
	Logger    *slog.Logger
}

func (r *Replacement) Run(ctx context.Context, d ReplacementDeps) // Decision 4; returns once the change ended

// pkg/funcd: the secrets provider runs the change that WithSecretsReplacement names; none by default
func WithSecretStores(mode secretsvc.Mode, keys aesgcm.Keys) Option
func WithSecretsReplacement(r *secretsvc.Replacement) Option

// internal/backup: Keys gains; internal/kvstore/badger: ChainManifest and Point gain it and SecretsKey
PreviousSecretsKey string `json:"previousSecretsKey,omitempty"` // a fingerprint, or "none"

// internal/backup/envelope: Config.SecretsKey becomes SecretsKeys, and gains Pending; Sealer.Keys names the previous key
// while Pending. The runner calls Keys as it does today, before it reads a store.
SecretsKeys aesgcm.Keys
Pending     func() bool // cmd/funcd: Replacement.Pending; nil, as in funcd upgrade: as long as one is configured
func ReadSecretsKeys(cfg config.Config) (aesgcm.Keys, error) // both files; replaces ReadSecretsKey

// internal/kvstore/badger: BackupConfig gains
SecretsKeys func() backup.Keys // cmd/funcd: Sealer.Keys; asked before each export's read, never in finish; nil: none

// internal/backup/escrow
func CheckSecretsKeys(named backup.Keys, have aesgcm.Keys, dir string) error // Decision 7; replaces CheckSecretsKey
```

```yaml
secrets:
  encryptionKeyFile: /etc/funcd/secrets-2.key
  previous:
    encryptionKeyFile: /etc/funcd/secrets-1.key
```

| Consumes | Exposes |
|---|---|
| `kvstore.Conditional`, `kvstore.KV`; `store.Engine`; `aesgcm.Seal` and `Open`; `envelope.Fingerprint`; `quota.Floor`; the hold; Badger's `Entry.WithDiscard` | the two configuration keys; the manifest fields; the column of `restore list`; the log lines of Decision 4 |

No new dependency.

## Implementation plan

1. `internal/platform/config`, `examples/funcdconfig.yaml`, `cmd/funcd/{main,credentials}.go`: the keys, their rules, the
   file check (ADR-0326), the start checks.
2. `internal/secrets/aesgcm`, `internal/store`: the keyring and `Reseal`.
3. `internal/kvstore` and both drivers: `DropOlder`; `internal/services/kv/quarantine.go`: `Copy`.
4. `internal/services/secret/{sealer,entries}.go`, `replacement.go` (NEW); `pkg/funcd`: the option and the provider's `Run`.
5. `internal/backup/{envelope,escrow,verify}`, `internal/kvstore/badger/{backup,chain}.go`, `internal/restore`,
   `cmd/funcd/{restore,restore_kv,upgrade}.go`.
6. Docs: the guide's Secrets and running pages, `examples/backup-escrow.md` (the rotation table), the blueprint's sentence,
   the rows above.

**Tests**: one `TestScenario…` per scenario; the keyring over the current, the previous, no key and a third one; `Reseal`
keeps object, `resourceVersion`, revision and watch; the sealer on a quarantined record; each refusal of Decision 1; a
manifest with and without the new fields; the check and the pass on the memory and the Badger driver; the change of config
Secrets with `kvstore.engine: memory`; a value that does not open, in a pass and in the quarantine; the KV export asks for
its keys before its read.
**Lane**: `secret-writer` on containerd: funcd restarts with a second key and the first as the previous one, waits for
Decision 4's log line, restarts without the first, and both languages read back what they wrote before, during and after.
**Done**: `scripts/agent/gate.sh` and the lane pass, and each scenario has its test.

## Review checklist

- [ ] Every write of a Secret value, the quarantine's copy and a Restore included, seals under the current key.
- [ ] The pass writes a Store's value only on the version it read, and a config Secret in the transaction that read it.
- [ ] A rewrite changes no object, `resourceVersion`, revision or event.
- [ ] No start serves a value that its keys do not open; the refusal names a fingerprint and no key.
- [ ] "Nothing needs the previous key" is logged only after a pass that met no error.
- [ ] A backup's keys are decided before its read; a restore refuses before it loads.
- [ ] A KV export after a change carries no value of before it.
- [ ] Without `secrets.previous`, a server opens, seals, backs up and restores as before.
- [ ] No log line, error or manifest holds a key or a value.

## Consequences

- **Positive**: a leaked key can be replaced, and a server that began without one can be given one, with one restart to load
  the configuration, as for any change of it, and no other interruption. ADR-0379's workaround ends.
- **Negative**: the restart is the operator's, and a second one, whenever it suits, takes the old key out. Each start reads
  every Store value's frame. A KV backup carries every rewritten value once more, and the change feed (`kvstore.cdc`) a
  put for each, as for a quarantine's copy. `CheckSecretsKey`, `ReadSecretsKey` and `WithSecretStores` change their
  signatures.
- **Risks accepted**: old copies, sealed under the old key or in plaintext, can stay in the database files until Badger
  compacts them, for months on a quiet server, and in backups until they expire. So a change protects what is written from
  then on: values that a leaked key, or plaintext on a lost disk, may have shown must be replaced themselves, and the guide
  says so. While `previous.none` is set, a value planted in plaintext is served; funcd logs at each start that it can go.
  A server whose previous key is lost cannot start with values that need it, as for the one key today (#93). A value that
  does not open and that enters or leaves the quarantine during the pass can escape it: the next start without the
  previous key then refuses and names it, and goes on once the key is back.

## Open questions

- A status of the change beyond the log, and more than one previous key: when an operator needs them (Alternatives D, H).

## References

- #1658 (this feature); board card "The operator replaces the Secrets key while funcd runs (ADR-0380)"; #93.
- Badger v4.9.6: `Entry.WithDiscard`, `Stream.Backup`, `DB.Flatten` and `Options.CompactL0OnClose`, read and tried
  2026-12-27: after a rewrite, a restart left every old version in the files; `Flatten` after it removed those of 20,000
  values and none of 200; a compaction at close left a part.
