---
title: Restore the platform
description: Bring a funcd server back from its backups after a loss, return to the previous version after an upgrade, and leave safe mode.
---

## Usage

`funcd restore` loads a [platform backup](platform-backup.md) into the data directories of a stopped server. The next
start of funcd is **held**: the API answers and Functions take calls, but no timer, blob source, Sensor, WorkflowRun,
App rollout, backup or clean-up acts until the operator has checked the data and releases the hold ([how it
works](../../platform/disaster-recovery.md#after-a-host-loss)).

These steps bring a lost server back on a new Linux host. They need root access to that host, an admin's token in
`FUNCD_TOKEN` for `funcdctl`, and a folder, `/mnt/recovery` here, that holds:

- `recovery.key`, an identity that opens the backups. Decrypt it first when a passphrase protects it
- `restore-credentials`, a key pair that can list and read the backup target, in the same form as the server's
  `backup-credentials`. A target that is a directory needs none: leave `--credentials-file` out
- `escrow/`, the [escrow set](platform-backup.md#keep-the-keys-that-a-restore-needs)

Keep the old server off. Two servers that back up to one target stop each other's backups.

1. [Install funcd](../../get-started/install.md#install-the-funcd-server), at the version that wrote the backups or a
   newer one. `funcd install` also starts it, so stop it:

   ```sh
   sudo systemctl stop funcd
   ```

2. Put the configuration back, with the files that it names:

   ```sh
   sudo mkdir -p /etc/funcd
   sudo cp -r /mnt/recovery/escrow/config/. /etc/funcd/
   ```

3. Move the data of that first start aside, since a restore loads only into empty directories:

   ```sh
   sudo mkdir /var/lib/funcd-before
   sudo mv /var/lib/funcd/store /var/lib/funcd/workflow /var/lib/funcd/eventstore /var/lib/funcd-before/
   ```

4. List the backups on the target that `funcdconfig.yaml` names:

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

5. Load the newest backup of the server's own data, then the KV data and the files of the Buckets:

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

   [Check a held server](#check-a-held-server) explains what to look for.

7. Release the hold:

   ```console
   $ funcdctl hold release
   released
   ```

A namespace that has a BackupSchedule stays held after this release, until its owner has [brought its data
back](index.md#bring-a-namespace-back-after-a-host-loss). Until then, its Functions answer 503, with `Retry-After:
30`, the S3 gateway refuses writes to its Buckets, and its Sites keep serving their files.

## Choose the point to restore

`funcd restore run` and `funcd restore inspect` take one of these points:

| Point | The backup that it names |
| --- | --- |
| `latest` | The newest one |
| `2026-12-27T23:09:00Z` | The newest one at that time, in RFC 3339 |
| `bbe35c3ef0937cd0/2` | That one, as the list prints it: its timeline and its number |
| `bbe35c3ef0937cd0-34` | The newest one from before the write that gave an object this `resourceVersion` |
| `verified` | The newest one that [`funcdctl backup verify`](platform-backup.md#verify-the-backups) has checked |
| `pre-upgrade` | The newest one that `funcd upgrade` wrote |

A **timeline** is the history of writes between two restores. Each restore starts a new one, which the list indents
under the backup that it loaded. When two timelines match a point and neither comes from the other, name one with
`--timeline`.

In the `STATE` column, `complete` is a backup that can be restored. `incomplete` has no manifest, since its run did
not finish. `abandoned` was written after the point that a later restore returned to: `latest`, a time, `verified` and
`pre-upgrade` skip it. `newer` was written by a newer minor version of funcd, which this one refuses to restore.

`funcd restore inspect` shows the content of a backup without restoring it: its objects per kind, the keys that it
needs, and the WorkflowRuns that had not ended. With `--diff`, it lists the objects that were added, removed or
changed since another point:

```sh
sudo funcd restore inspect latest --diff bbe35c3ef0937cd0/1 --credentials-file /mnt/recovery/restore-credentials --identity /mnt/recovery/recovery.key
```

The KV data and the files have points of their own. `funcd restore kv 1/0` and `funcd restore blob 1` load the points
`1/0` and `1` of the list. Without a point, each command loads the newest one.

When `blob.target` keeps the files in a bucket that stores their versions, set every file back to its version at a
time instead. The time must lie within `blob.versionRetention`, and `--store-credentials-file` names a key pair that
can read the versions:

```sh
sudo funcd restore blob --at 2026-12-27T23:09:00Z --store-credentials-file /mnt/recovery/store-credentials
```

## Give a backup its keys

`funcd restore run` checks the keys before it writes anything, and its refusal names the fingerprint that it misses.

- **The Secrets key.** Each key that the list shows under `SECRETS KEY` must be configured, as
  `secrets.encryptionKeyFile` or as `secrets.previous.encryptionKeyFile`. To restore a backup from before a change of
  the key, name its key as the previous one: after the release, funcd encrypts the values again with the current one.
  A backup that shows two keys was written during a change. Name the first as the current key and the second as the
  previous one.
- **The master secret.** funcd finds it in the folder that `--escrow` names, and puts it back in place. When it is
  lost, `--new-master-secret` restores without it, and prints each S3 key pair and Lake token that changes.

An interrupted restore leaves a partial load, and funcd refuses to start on it. Empty the directories again, then run
the same command.

## Check a held server

`funcdctl hold status` prints what the restore loaded, and what needs a decision before or after the release:

| Part of the status | What it means |
| --- | --- |
| `report.counts` and `counts` | The number of objects of each kind in the backup, and now. They are equal right after a restore. |
| `functionsNotReady` | Functions that cannot serve yet. One whose image its registry has lost stays in this list until the image is pushed again. |
| `pausedRuns` | WorkflowRuns that had not ended, which the restore paused. After the release, [`funcdctl workflow resume`](../tools/funcdctl/spec.md#funcdctl-workflow-resume) continues one from its recorded progress, and `funcdctl workflow cancel` ends it. |
| `report.cancelledByRestore` | JobRuns that had not ended. They are `Cancelled` with the reason `Restored`, since a backup cannot tell whether they went on. Start a new run where the work is still needed. |
| `deadLetters` | Events that no Sensor could deliver. They wait for [`funcdctl eventing dlq replay`](../tools/funcdctl/spec.md#funcdctl-eventing-dlq-replay). |
| `pending` | For each blob EventSource, the number of files whose events the release sends, since the source has no record of them. |
| `orphans`, `secretOrphans`, `bucketOrphans`, `sqlOrphans`, `addonOrphans`, `volumeOrphans` | Data whose object the backup does not hold. Apply the object before the release to keep its data in place. |
| `namespaces` | The namespaces that stay held after the release. |

To mark the files of a blob EventSource as seen instead of sending their events, name it in the release:

```sh
funcdctl hold release --advance team/uploads
```

## Bring back data from the quarantine

At its first start after the release, funcd moves the data that no object names into its **quarantine**, and deletes
it after `storage.quarantineRetention`, 168 hours by default. This applies to a KVStore, a Secret of type `Store`, a
Bucket, a SQL database, a Function's volume with `deletion: delete`, and the storage of an add-on object. An add-on
object that is deleted with `deletion: retain`, its default, also leaves its storage there. `funcdctl hold status`
lists each entry under `quarantine`, with the time `until` which funcd keeps it.

Apply the object again, then return its data. The object must exist and hold no data:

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
an add-on object is in `providers/addonobject` in the same way. Move it with `mv`, which keeps the owner of its files.

## Bring back one object

`funcd restore inspect` prints one object of a backup as a manifest, which `funcdctl apply` creates again. The server
keeps running:

```sh
sudo funcd restore inspect latest --object Secret/default/app-key --secrets-key /mnt/recovery/escrow/secrets/secrets-1.key --reveal-secrets --credentials-file /mnt/recovery/restore-credentials --identity /mnt/recovery/recovery.key > app-key.yaml
funcdctl apply -f app-key.yaml
```

Only a Secret needs `--secrets-key`, once per key that the backup names, and `--reveal-secrets`: without it, the word
`REDACTED` replaces each value. Delete the file afterwards, since it holds the values. A Secret of type `Store` comes
back without its values, which are part of the KV data.

## Roll back an upgrade

`funcd upgrade` writes a backup with the old version before it installs the new one, and keeps the old binary beside
it as `funcd.previous`. It prints the point of that backup, which `safemode.json` in `storage.dataDir` also holds.
Below, that point is `289855a02454fb6f/4`. The point `pre-upgrade` can belong to another upgrade.

A rollback loses every write to the API since that backup. It leaves the KV data and the files of the Buckets as they
are: a release that changes their format says how to roll it back.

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

   It is held again. [Check it](#check-a-held-server), then release the hold:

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
When the data is damaged, move it aside as in [Usage](#usage) and restore the point `verified`.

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

1. Before the first start on the restored data, add these settings to that host's `funcdconfig.yaml`. On a server that
   runs Functions in containers, the restored ones then reach nothing outside the host, so none of them sends an email
   or charges a card twice:

   ```yaml
   server:
     network:
       egress: true
       egressGatewayPort: 15080
       internalAllow:
         - 10.63.0.1:9000
   ```

   `internalAllow` names the address of the S3 gateway, for Functions that use a Bucket. Leave it out when none does.
   Leave `dnsForwarderPort` out in any case, since it would let through what the EgressPolicies allow.
2. The restore has compared each file with its checksum, and opened each Secret with the configured keys. Compare the
   two counts of `funcdctl hold status`, read an object of each kind, and call a Function of a namespace that is not
   held. The time from the first command to the first answer is the recovery time to plan with.
3. Never release the hold. A released copy backs up to the target of the live server, which stops the backups of both.
4. Remove funcd and its data from the host afterwards, since they hold a copy of every Secret.

## CLI errors

`funcd restore` stops before it writes anything with these errors, and the last one stops a start of funcd:

| Error | Action |
| --- | --- |
| `<directory> is not empty: a restore loads into empty directories` | Move the content of the directory aside. |
| `it holds Secret values under the secrets key <fingerprint>` | [Configure that key](#give-a-backup-its-keys), as the current or the previous one. The message names the escrow file that holds it. |
| `needs master secret <fingerprint>` | Give the folder of the escrow set with `--escrow`, or restore with `--new-master-secret`. |
| `was written by funcd <version>, newer than this funcd` | Install that version or a newer one. |
| `restore <command>, begun <time>, was interrupted` | Empty the directories that the command loads, and run it again. |
