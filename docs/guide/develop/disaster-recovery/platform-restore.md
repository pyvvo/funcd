---
title: Restore the platform
description: Bring a funcd server back from its backups after a loss, return to the previous version after an upgrade, and leave safe mode.
---

## Usage

`funcd restore` loads a [platform backup](platform-backup.md) into the data directories of a stopped server. The next
start of funcd is **held**: the API answers, and Functions take calls except in a namespace that has a BackupSchedule,
but no timer, blob source, Sensor, WorkflowRun, JobRun, App rollout, backup or clean-up acts until the operator has
checked the data and releases the hold ([how it works](../../platform/disaster-recovery.md#after-a-host-loss)).

These steps bring a lost server back on a new Linux host, with the service that `funcd install` sets up. They need
root access to that host, funcdctl, and a folder, `/mnt/recovery` here, with:

- `recovery.key`, an identity that opens the backups. Decrypt it first when a passphrase protects it
- `restore-credentials`, a key pair that can list and read the backup target, in the same form as the server's
  `backup-credentials`. A target that is a directory needs none: leave `--credentials-file` out
- `escrow/`, the [escrow set](platform-backup.md#keep-the-keys-that-a-restore-needs)

funcdctl needs the token of an admin in `FUNCD_TOKEN`. The escrow set holds it, under `escrow/config/`, in the file
that `tokenFile` names.

Keep the old server off. Two servers that back up to one target stop each other's backups.

The service always keeps its data in `/var/lib/funcd`, while the `funcd` commands of this page use the folder that
`storage.dataDir` names in `funcdconfig.yaml`, the same one by default. When that key names another folder, a restore
loads the data where the service does not look.

1. [Install funcd](../../get-started/install.md#install-the-funcd-server), at the version that wrote the backups: the
   column `FUNCD` of step 4 shows it, and `git checkout <version>` selects it in the clone. A newer version restores
   them too, unless a release in between has changed how funcd stores an object. `funcd install` also starts funcd, so
   stop it:

   ```sh
   sudo systemctl stop funcd
   ```

2. Put the configuration back, with the files that it names:

   ```sh
   sudo mkdir -p /etc/funcd
   sudo cp -r /mnt/recovery/escrow/config/. /etc/funcd/
   ```

   Remove `storage.dataDir` from `funcdconfig.yaml` when it names another folder than `/var/lib/funcd`. Put back each
   file that the configuration names outside `/etc/funcd` too. When the escrow set has a `tls` folder, also run
   `sudo cp -r /mnt/recovery/escrow/tls /var/lib/funcd/`.

3. Move the data of that first start aside, since a restore loads only into empty directories. funcd creates these
   folders within a few seconds of its start; leave out one that does not exist:

   ```sh
   sudo mkdir /var/lib/funcd-before
   sudo mv /var/lib/funcd/store /var/lib/funcd/workflow /var/lib/funcd/eventstore /var/lib/funcd-before/
   ```

4. List the backups on the target that `funcdconfig.yaml` names. funcd calls a backup of its own data a
   **generation**. The second list shows the copies of the files of the Buckets, and the third those of the KV data:

   ```console
   $ sudo funcd restore list --credentials-file /mnt/recovery/restore-credentials
   GENERATION                           CLASS        AT                       FUNCD          SECRETS KEY                        STATE
   bbe35c3ef0937cd0/1                   verified     2026-12-27T23:07:48.616Z v0.60.0        c4de453d5b6d4285                   complete
   bbe35c3ef0937cd0/1                   weekly       2026-12-27T23:07:48.616Z v0.60.0        c4de453d5b6d4285                   complete
   bbe35c3ef0937cd0/2                   hourly       2026-12-27T23:08:48.615Z v0.60.0        c4de453d5b6d4285                   complete
   bbe35c3ef0937cd0/3                   hourly       2026-12-27T23:09:48.615Z v0.60.0        c4de453d5b6d4285                   complete

   BLOB GENERATION  EPOCH        AT                       STATE
   1                1            2026-12-27T23:07:48.000Z complete
   2                1            2026-12-27T23:08:48.000Z complete
   3                1            2026-12-27T23:09:48.000Z complete

   KV POINT                 CLASS        AT                       FUNCD          SECRETS KEY                        STATE
   1/0                      weekly       2026-12-27T23:07:48.618Z v0.60.0        c4de453d5b6d4285                   restorable
   1/1                      weekly       2026-12-27T23:08:48.614Z v0.60.0        c4de453d5b6d4285                   restorable
   ```

   `CLASS` names the expiry rule that applies to a generation, or says that it was verified or written before an
   upgrade. `EPOCH` counts the full copies of the files. A KV point such as `1/1` is a full copy, `1/0`, with the
   changes up to its time, and it is `restorable` when the target still holds all of them. Between two full copies,
   funcd writes a point only after a change, so the newest one can be older than the newest generation with nothing
   missing.

5. Load the newest generation, then the KV data and the files of the Buckets:

   ```console
   $ sudo funcd restore run latest --credentials-file /mnt/recovery/restore-credentials --identity /mnt/recovery/recovery.key --escrow /mnt/recovery/escrow
   restored bbe35c3ef0937cd0/3 as timeline 289855a02454fb6f in 18ms; the platform is held: start funcd, read `funcdctl hold status`, then `funcdctl hold release`
   $ sudo funcd restore kv --credentials-file /mnt/recovery/restore-credentials --identity /mnt/recovery/recovery.key
   restored KV point 1/1 (2026-12-27T23:08:48.614Z) into /var/lib/funcd/kv; the platform is held: start funcd, read `funcdctl hold status`, then `funcdctl hold release`
   $ sudo funcd restore blob --credentials-file /mnt/recovery/restore-credentials --identity /mnt/recovery/recovery.key
   restored blob generation 3 (9 objects); the platform is held: start funcd, read `funcdctl hold status`, then `funcdctl hold release`
   ```

   Skip `restore kv` when the list shows no KV point, and `restore blob` when it shows no blob generation. The files
   that these commands create belong to the owner of the data directory.

6. Start funcd:

   ```sh
   sudo systemctl start funcd
   ```

   Read the state of the hold. Repeat the command until the server answers, which takes a few seconds:

   ```sh
   funcdctl hold status
   ```

   The answer must show `held: true`. With `held: false`, funcd has started on another folder than the restored one.
   Stop it at once and correct `storage.dataDir`. Then go on from step 3 with a new folder, and move `kv` and `blob`
   there too when they hold anything. This start may already have written empty copies to the target: list the backups
   again, and in step 5 name the KV point and the blob generation from before that start.
   [Check a held server](#check-a-held-server) explains the rest of the answer.

7. Release the hold:

   ```console
   $ funcdctl hold release
   released
   ```

   The backups go on after the release: the KV data within 30 seconds, the server's own data and the files within an
   hour, with the default settings. Check it then: `funcdctl backup status` must show a `lastSuccessTime` later than
   the release for each of them that the server backs up, and no `lastFailure`.

8. Take `/mnt/recovery` off the server, so that no identity stays on it: unmount it when it is a disk, and delete it
   only when it is a copy. Then delete `/var/lib/funcd-before`. Do the same after the other tasks of this page.

A namespace that has a BackupSchedule stays held after this release. Its Functions answer 503, with `Retry-After: 30`,
the S3 gateway refuses writes to its Buckets, and its Sites keep serving their files. An admin
[brings its missing data back](index.md#bring-a-namespace-back-after-a-host-loss) from its own Backups, then runs
`funcdctl hold release --namespace <namespace>`. SQL databases, volumes and the storage of add-on objects come back
only in this way, since no platform backup holds them. The KV data and the files of step 5 can be newer than the
newest Backup, and a Restore in place replaces what it names: name only the stores that need it.

## Choose the point to restore

[`funcd restore run`](../running-funcd/spec.md#funcd-restore-run) and
[`funcd restore inspect`](../running-funcd/spec.md#funcd-restore-inspect) take one of these points:

| Point | The generation that it names |
| --- | --- |
| `latest` | The newest one |
| `2026-12-27T23:09:00Z` | The newest one at that time, in RFC 3339 |
| `bbe35c3ef0937cd0/2` | That one, as the list prints it: its timeline and its number |
| `bbe35c3ef0937cd0-34` | The newest one from before the write that gave an object this `resourceVersion` |
| `verified` | The newest one that [`funcdctl backup verify`](platform-backup.md#verify-the-backups) has checked |
| `pre-upgrade` | The newest one that `funcd upgrade` wrote |

A **timeline** is the history of writes between two restores. Each restore starts a new one, which the list indents
under the generation that it loaded. When two timelines match a point and neither comes from the other, name one with
`--timeline`.

In the `STATE` column, a `complete` generation can be restored. An `incomplete` one has no manifest, since its run did
not finish. An `abandoned` one was written after the point that a later restore returned to: `latest`, a time,
`verified` and `pre-upgrade` skip it. A `newer` one was written by a newer minor version of funcd, and this one
refuses to restore it.

**A second restore can stop the backups.** This happens when it goes back to a point from before an earlier restore,
such as the same point again, and funcd has written backups since that earlier restore. funcd then takes those for the
backups of another server, and writes none of its own: `funcdctl backup status` shows `is another writer's` under
`lastFailure`. The backups need a new place: another `prefix` in `backup.target`, or another directory. Name it in the
policies of both key pairs, in the expiry rules and in the command that verifies the backups, then in
`funcdconfig.yaml`, and restart funcd. The old backups stay where they are. Copy the configuration to the escrow set
again.

`funcd restore inspect` shows the content of a generation without restoring it: its objects per kind, the keys that it
needs, and the WorkflowRuns that had not ended. With `--diff`, it lists the objects that were added, removed or
changed since another point. It compares the values of Secrets only with `--secrets-key`:

```sh
sudo funcd restore inspect latest --diff bbe35c3ef0937cd0/1 --credentials-file /mnt/recovery/restore-credentials --identity /mnt/recovery/recovery.key
```

The KV data and the files have points of their own. With the flags of step 5 of [Usage](#usage),
`funcd restore kv 1/0` and `funcd restore blob 1` load the points `1/0` and `1` of the list. Without a point, each
command loads the newest one. For an older generation, name the KV point and the blob generation whose `AT` is closest
to it. When the restore has to leave out a bad change, name the newest ones from before that change instead. All these
commands read `backup.target`, or `kvstore.backup.target` for the KV data when it is set, and `--from` names another
target.

When `blob.target` keeps the files in a bucket, the list shows no blob generation, since the versions of the bucket
are the backup. With funcd stopped, set every file back to its version at a time within
[`blob.versionRetention`](../running-funcd/spec.md#funcdconfigyaml), which must be set. `--store-credentials-file`
names a key pair that can read the versions:

```sh
sudo funcd restore blob --at 2026-12-27T23:09:00Z --store-credentials-file /mnt/recovery/store-credentials
```

## Give a backup its keys

`funcd restore run` and `funcd restore kv` check the keys before they write anything, and a refusal names the
fingerprint that is missing.

- **The Secrets key.** Each key that the list shows under `SECRETS KEY` must be configured, as
  `secrets.encryptionKeyFile` or as `secrets.previous.encryptionKeyFile`. To restore a backup from before a change of
  the key, name its key as the previous one: after the release, funcd encrypts the values again with the current one.
  A backup that shows two keys was written during a change. Name the first as the current key and the second as the
  previous one. When the list shows `-` or `none`, the values were not encrypted. A server that sets
  `secrets.encryptionKeyFile` then needs `secrets.previous.none: true`, and encrypts them after the release. A server
  without a key needs neither setting.
- **The master secret.** funcd finds it in the folder that `--escrow` names, and puts it back in place. When
  `s3gateway.masterSecretFile` is set, put the file back at that path instead. When the master secret is lost,
  `--new-master-secret` restores without it, and prints each S3 key pair and Lake token that changes.

An interrupted restore leaves a partial load, and funcd refuses to start on it. Empty only the directories that the
interrupted command loads, then run it again: `store`, `workflow` and `eventstore` for `restore run`, `kv` for
`restore kv`, and `blob` for `restore blob`.

## Check a held server

`funcdctl hold status` prints what the restore loaded, and what needs a decision before or after the release:

| Part of the status | What it means |
| --- | --- |
| `report.counts` and `counts` | The number of objects of each kind that the restore loaded, and now. They differ only by what funcd has added or removed since, such as the records of Backups. |
| `functionsNotReady` | Functions that cannot serve yet. One whose image its registry has lost stays in this list until the image is pushed again. |
| `pausedRuns` | WorkflowRuns that are paused and have not ended. `report.pausedByRestore` names those that the restore paused. After the release, [`funcdctl workflow resume`](../tools/funcdctl/spec.md#funcdctl-workflow-resume) continues one from its recorded progress, and `funcdctl workflow cancel` ends it. |
| `report.cancelledByRestore` | JobRuns that had not ended. They are `Cancelled` with the reason `Restored`, since a backup cannot tell whether they went on. Start a new run where the work is still needed. |
| `deadLetters` | Events that no Sensor could deliver. After the release, [`funcdctl eventing dlq replay`](../tools/funcdctl/spec.md#funcdctl-eventing-dlq-replay) sends one again. |
| `pending` | For each blob EventSource, the number of files whose events the release sends, since the source has no record of them. |
| `orphans`, `secretOrphans`, `bucketOrphans`, `sqlOrphans`, `addonOrphans`, `volumeOrphans` | Data that no restored object names, by kind: KV data, Secrets of type `Store`, Buckets, SQL databases, add-on objects and volumes. |
| `namespaces` | The namespaces that stay held after the release. |

To mark the files of a blob EventSource as seen instead of sending their events, name it in the release:

```sh
funcdctl hold release --advance team/uploads
```

Data without an object is newer than the restored generation. To keep it in place, apply its object before the
release. When a Function or an App declares the object, apply that Function or App instead. An App creates its objects
only after the release, so their data stays in this list until then. funcd moves the rest into the
[quarantine](#bring-back-data-from-the-quarantine). Two sorts of data behave otherwise:

- **A table that its KVStore does not declare**, which `orphans` shows as `<namespace>/<store>/<table>/`. funcd
  deletes its keys after the release, with no quarantine, and refuses to add the table before the release. To keep
  them, restore a generation from after the table was added.
- **A volume.** A Function that is applied again does not get its old volume back. After the release, a volume with
  `deletion: delete` goes to the quarantine. One with `retain` stays in place, and a Function binds it with
  [`ref`](../workloads/function/spec.md#functionspecvolumes).

## Bring back data from the quarantine

At its first start after the release, funcd moves the data that no object names into its **quarantine**, and deletes
it after `storage.quarantineRetention`, 168 hours by default. An add-on object that is deleted with
`deletion: retain`, its default, also leaves its storage there. `funcdctl hold status` lists each entry under
`quarantine`, with the time `until` which funcd keeps it.

Apply the object again, then return its data. When a Function or an App declares the object, apply that Function or
App instead. The object must exist and hold no data:

```console
$ funcdctl quarantine return secret default/demo-token
returned the quarantined data of secret default/demo-token
```

[`funcdctl quarantine return`](../tools/funcdctl/spec.md#funcdctl-quarantine-return) takes `kvstore`, `bucket`,
`secret`, or `volume` with `<namespace>/<function>/<volume>`.

A SQL database or an add-on object comes back by hand. Apply the object again and wait until it is `Ready`. Then stop
funcd, and put the entry in place of the new, empty directory. For the SQLDatabase `notes-db` of the namespace
`default`:

```sh
sudo systemctl stop funcd
sudo rm -r /var/lib/funcd/providers/sqldatabase/default/notes-db
sudo mv /var/lib/funcd/providers/.quarantine/sqldatabase/default/notes-db/<entry> /var/lib/funcd/providers/sqldatabase/default/notes-db
sudo systemctl start funcd
```

The folder `<entry>` is named after the time when the data was moved, such as `20261227T230143.083Z`. The storage of
an add-on object is in `/var/lib/funcd/providers/addonobject/<namespace>/<name>`, and its entry in
`/var/lib/funcd/providers/.quarantine/addonobject/<namespace>/<name>`. Move it with `mv`, which keeps the owner of its
files.

## Bring back one object

`funcd restore inspect` prints one object of a generation as a manifest, which `funcdctl apply` creates again. The
server keeps running:

```sh
umask 077
sudo funcd restore inspect latest --object Secret/default/app-key --secrets-key /mnt/recovery/escrow/secrets/secrets-1.key --reveal-secrets --credentials-file /mnt/recovery/restore-credentials --identity /mnt/recovery/recovery.key > app-key.yaml
funcdctl apply -f app-key.yaml
rm app-key.yaml
```

Only a Secret needs `--secrets-key`, once per key that the generation names, and `--reveal-secrets`. Never apply a
Secret that was printed without `--reveal-secrets`: each of its values is the word `REDACTED`, in base64. A Secret of
type `Store` comes back without its values, which are part of the KV data.

## Roll back an upgrade

`funcd upgrade` writes a generation with the old version before it installs the new one, and keeps the old binary
beside it as `funcd.previous`. It prints the point of that generation, which `safemode.json` in the data directory
also holds. Below, that point is `289855a02454fb6f/4`. The point `pre-upgrade` can belong to another upgrade. An
upgrade with `--no-snapshot` writes no generation, so it cannot be rolled back.

A rollback loses every write to the API since that generation. It leaves the KV data and the files of the Buckets as
they are, but funcd deletes the keys of a [table that the restored KVStore does not declare](#check-a-held-server).
When those keys matter, copy `/var/lib/funcd/kv` aside while funcd is stopped. A release that changes the format of
these data says how to roll it back. The steps need the folder `/mnt/recovery` of [Usage](#usage).

1. Stop funcd, and move these three directories aside. Leave `kv` and `blob` in place:

   ```sh
   sudo systemctl stop funcd
   sudo mkdir /var/lib/funcd-upgraded
   sudo mv /var/lib/funcd/store /var/lib/funcd/workflow /var/lib/funcd/eventstore /var/lib/funcd-upgraded/
   ```

2. Restore with the old binary, since a version refuses the backups of a newer one, then put that binary back:

   ```sh
   sudo /usr/local/bin/funcd.previous restore run 289855a02454fb6f/4 --credentials-file /mnt/recovery/restore-credentials --identity /mnt/recovery/recovery.key --escrow /mnt/recovery/escrow
   sudo mv /usr/local/bin/funcd.previous /usr/local/bin/funcd
   ```

3. When safe mode has stopped funcd, clear its count:

   ```sh
   sudo funcd safe-mode reset
   ```

4. Start funcd:

   ```sh
   sudo systemctl start funcd
   ```

   `funcdctl hold status` must show `held: true`, as in step 6 of [Usage](#usage).
   [Check the server](#check-a-held-server), then release the hold:

   ```sh
   funcdctl hold release
   ```

5. Release each namespace that has a BackupSchedule. The restore holds it as after a loss, but its data is still in
   place:

   ```sh
   funcdctl hold release --namespace default
   ```

## Leave safe mode

funcd counts its **unclean starts** in a row: those that ended in an error or a crash within
`recovery.safeMode.stableAfter`, 10 minutes by default. A fault outside funcd counts too, such as another program on
its port.

- After `recovery.safeMode.afterCrashes` unclean starts, 3 by default, the next start is held, with the reason
  `safe-mode`. A crash that a timer, a Sensor, a run or a backup causes does not come back while the hold lasts. Fix
  its cause, then run `funcdctl hold release`. The count returns to 0 at a clean stop, or once funcd has run for
  `recovery.safeMode.stableAfter`.
- After twice as many, funcd exits with the status 70 before it opens any data, and systemd does not start it again.
  The log shows the last error, and the commands of a restore:

  ```sh
  sudo journalctl -u funcd | grep "safe mode"
  ```

Read the last error first. When its cause lies outside the data, such as a port in use, fix that cause. No restore is
needed, and nothing is lost. When an upgrade to this version began the crashes, [roll it back](#roll-back-an-upgrade).
When funcd's own data is damaged, move `store`, `workflow` and `eventstore` aside as in [Usage](#usage), and restore
the point `verified`. The KV data and the files can stay in place.

Then clear the count, and start funcd:

```sh
sudo funcd safe-mode reset
sudo systemctl start funcd
```

This start is held too. [Check the server](#check-a-held-server), then release the hold:

```sh
funcdctl hold release
```

## Rehearse a restore

Rehearse the steps of [Usage](#usage) on a spare host before a loss makes them necessary, and measure how long they
take:

1. Before the first start on the restored data, change `funcdconfig.yaml` on that host. When `blob.target` is set,
   name a copy of the bucket there, with versioning on, since the rehearsal would otherwise change the files of the
   live server. Then add the settings below. On a server that runs Functions in containers, the restored ones then
   reach nothing outside the host, so none of them sends an email or charges a card twice:

   ```yaml
   server:
     network:
       egress: true
       egressGatewayPort: 15080
       internalAllow:
         - 10.63.0.1:9000
   ```

   `internalAllow` names the address of the S3 gateway, for Lakes and for Functions that use an S3 client. Leave it out
   when the server has neither. For each Lake that a Function queries, add an entry with funcd's bridge address,
   `10.63.0.1` by default, and the port in the Lake's `status.proxyPort`, since no EgressPolicy applies during the
   rehearsal.
   Remove `dnsForwarderPort` when the file has it, since it would let through what the EgressPolicies allow.
2. The restore has compared each file with its checksum, and opened each Secret with the configured keys. Compare the
   `counts` of `funcdctl hold status` with those of the live server, read an object of each kind, and call a Function
   of a namespace that is not held. The time from the first command to the first answer is the recovery time to plan
   with.
3. Never release the hold. A released copy backs up to the target of the live server, which stops the backups of both.
4. Remove funcd and its data from the host afterwards, since they hold a copy of every Secret. Take `/mnt/recovery`
   off the host as in step 8 of [Usage](#usage), and delete the copy of the bucket:

   ```sh
   sudo funcd uninstall
   sudo rm -rf /var/lib/funcd /var/lib/funcd-before /etc/funcd
   ```

## CLI errors

`funcd restore` stops with these errors and leaves nothing behind. The last one stops a start of funcd:

| Error | Action |
| --- | --- |
| `is not empty: a restore loads into empty directories`, `a KV restore writes into an empty directory` or `a restore writes into an empty store` | Move the content of the directory that the message names aside. For the last one, that is `blob` in the data directory. |
| `it holds Secret values under the secrets key <fingerprint>` or `it holds Secret values in plaintext` | [Configure that key](#give-a-backup-its-keys). The first message names the escrow file that holds it. |
| `needs master secret <fingerprint>` | Give the folder of the escrow set with `--escrow`, or the file that `s3gateway.masterSecretFile` names. Without the master secret, add `--new-master-secret`. |
| `was written by funcd <version>, newer than this funcd` | Install that version or a newer one. |
| `store.decode: unmarshal <kind>` | This version cannot read an object of the older one that wrote the backup. Install that older version. |
| `restore <command>, begun <time>, was interrupted` | [Empty the directories](#give-a-backup-its-keys) that the command loads, and run it again. |
