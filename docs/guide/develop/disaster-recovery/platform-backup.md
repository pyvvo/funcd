---
title: Back up the platform
description: Turn on the backups of a funcd server, encrypt them for keys that stay off the server, and keep the keys that a restore needs.
---

## Usage

A funcd server copies its own data to an S3 bucket or a directory, once an hour by default: every object of the API,
the progress of the WorkflowRuns, and the events that no Sensor could deliver ([how it
works](../../platform/disaster-recovery.md#platform-backup)). The operator turns this platform backup on for the whole
server. The owner of a namespace backs up its stores with a [BackupSchedule](index.md) instead.

funcd encrypts each backup with [age](https://github.com/FiloSottile/age/blob/main/README.md) for two or more public
keys, its **recipients**. The private key of each one, its **identity**, stays off the server, so funcd cannot read
the backups that it writes.

The steps need the `age` commands on a machine other than the server, root access to the server, a bucket that
survives the loss of the server, such as one of another provider, and the token of an admin: one that
[`auth.credentials`](../running-funcd/spec.md#funcdconfigyaml) gives the role `admin`. The built-in token is no admin.

1. On the other machine, create two identities, and write their public keys to one file:

   ```sh
   age-keygen -o operator.key
   age-keygen -o recovery.key
   age-keygen -y operator.key > backup-recipients.txt
   age-keygen -y recovery.key >> backup-recipients.txt
   ```

   Either identity opens every backup. Keep the two in different places, and `recovery.key` offline. Create both with
   the same release of age: recent releases create post-quantum keys (`age1pq1…`), older ones X25519 keys (`age1…`),
   and funcd refuses to start with one of each. It takes no SSH key and no age plugin.

2. On the server, write the bucket's key pair to a file that only funcd's user can read:

   ```sh
   sudo mkdir -p /etc/funcd
   sudo install -m 600 /dev/null /etc/funcd/backup-credentials
   sudo tee /etc/funcd/backup-credentials > /dev/null <<'END'
   [default]
   aws_access_key_id = <access key ID>
   aws_secret_access_key = <secret access key>
   END
   ```

   Allow this key pair to list the bucket and to put objects, but not to read or delete them. A stolen server can then
   neither read nor erase its backups. The [backup lifecycle
   guide](https://github.com/pyvvo/funcd/blob/main/examples/backup-lifecycle.md#the-box-credential-backupcredentialsfile)
   shows the policy.

   Then copy `backup-recipients.txt` to `/etc/funcd/`.

3. Name the target and the recipients in `funcdconfig.yaml`:

   ```yaml
   backup:
     target: s3://funcd-backups?region=eu-west-1&prefix=prod/
     credentialsFile: /etc/funcd/backup-credentials
     encryption:
       recipients:
         - /etc/funcd/backup-recipients.txt
   kvstore:
     engine: badger
     backup:
       enabled: true
   ```

   `target` is an `s3://` URL, with an `endpoint` parameter for an S3 server that is not AWS, or `file:///` and the
   absolute path of a directory on another disk. `kvstore` keeps the KV data on disk and copies it to the same target,
   every 30 seconds by default. The KV data includes the values of Secrets of type
   [`Store`](../services/secrets/index.md#keep-a-value-that-a-function-writes). funcd also copies the files of the
   Buckets there, as long as it keeps them on the server.

4. Restart funcd, which makes the first backup at once:

   ```sh
   sudo systemctl restart funcd
   ```

   Set `FUNCD_TOKEN` to the admin's token, and repeat this command until it shows `lastSuccessTime`:

   ```console
   $ funcdctl backup status
   earliestRestorePoint: "2026-12-27T22:51:23.000Z"
   enabled: true
   held: false
   interval: 1h
   lastSuccessTime: "2026-12-27T22:51:23.000Z"
   nextRunTime: "2026-12-27T23:51:23.637Z"
   rpo: 2h
   rpoRisk: true
   streams:
     blob:
       lastSuccessTime: "2026-12-27T22:51:23.641Z"
     kv:
       lastSuccessTime: "2026-12-27T22:51:23.646Z"
   ```

   `rpoRisk` is `true` until a recent backup has been [verified](#verify-the-backups).

funcd deletes nothing on the target. At its start it logs one expiry rule for each prefix, on the lines that contain
`set one lifecycle expiry`. Set these rules on the bucket, as the [backup lifecycle
guide](https://github.com/pyvvo/funcd/blob/main/examples/backup-lifecycle.md#s3-lifecycle) shows.

## Keep the keys that a restore needs

A restore also needs keys that only the server holds. Keep a copy of them, the **escrow set**, away from the server
and from every backup target:

```text
escrow/
├── secrets/    each Secrets key that a kept backup names, under any file name
├── master/     each master secret that a kept backup names, under any file name
├── config/     a copy of /etc/funcd: funcdconfig.yaml and the files that it names
└── tls/        the certificate and its key, when funcd serves HTTPS
```

- The **Secrets key** is the file that `secrets.encryptionKeyFile` names. It encrypts the values of every Secret, in
  the backups too.
- The **master secret** is the file that `s3gateway.masterSecretFile` names, else `s3gateway/master.key` in
  `storage.dataDir`. funcd derives from it the S3 key pairs of Functions and Lakes and the tokens that open Lakes. It
  creates the file also while the S3 gateway is off.
- The certificate and its key are in `tls` in `storage.dataDir`, unless `server.tls.certFile` and `server.tls.keyFile`
  name other files.

These commands create the set on a server whose `storage.dataDir` is the default, `/var/lib/funcd`:

```sh
umask 077
mkdir -p escrow/secrets escrow/master
sudo cat /etc/funcd/secrets-1.key > escrow/secrets/secrets-1.key
sudo cat /var/lib/funcd/s3gateway/master.key > escrow/master/master.key
sudo cp -r /etc/funcd escrow/config
sudo chown -R "$(id -u)" escrow
```

Move the folder off the server, and copy the files again after each change of the configuration or of a key. A restore
finds a key by its **fingerprint**, which funcd computes from the exact bytes of the file, and follows symbolic links.
Copy each key file as it is: an editor that adds a newline changes the fingerprint.

## Verify the backups

`funcdctl backup verify` reads the newest backup from the target. It compares every part with its checksum, decrypts
all of it, and looks up its keys in the escrow set. Run it on a machine other than the server, with a key pair that
can also read the target and put objects under `gen/verified/`:

```console
$ funcdctl backup verify --target 's3://funcd-backups?region=eu-west-1&prefix=prod/' --credentials-file restore-credentials --identity operator.key --escrow escrow
generation 1 verified: 2 records, keys found in the escrow set; pinned under gen/verified/
```

It copies the backup under `gen/verified/`, where funcd finds it: `rpoRisk` returns to `false`, and turns `true` again
once the newest verified backup is older than `backup.objectives.rpo`, 2 hours by default. Run the command from a
timer, every 30 minutes with the default settings: half the difference between `backup.objectives.rpo` and
`backup.interval`.

A backup that passes shows that its parts and keys are complete. Only a
[rehearsal](platform-restore.md#rehearse-a-restore) shows that a restore works, and how long it takes.

## Replace a key

Keep an identity or a key as long as a kept backup names it.

| Key | How to replace it | The backups from before |
| --- | --- | --- |
| An identity | Create a new one, put its public key in the recipients file in place of the old one, and restart funcd. | They stay encrypted for the old recipients, since funcd cannot read them. Keep the old identity until they expire. |
| The Secrets key | Follow [Replace the key that encrypts Secrets](../running-funcd/index.md#replace-the-key-that-encrypts-secrets), and add the new key to `escrow/secrets/`. | They need the old key. Keep it while `funcd restore list` shows its fingerprint under `SECRETS KEY`. |
| The master secret | A running server has no procedure for it. A restore with [`--new-master-secret`](platform-restore.md#give-a-backup-its-keys) starts with a new one. | They name the old one. |
| A certificate or a setting | Change it, and copy it to the escrow set again. | They do not hold it. |

## Store the backups without encryption

[`backup.encryption.none: true`](../running-funcd/spec.md#funcdconfigyaml) stores the backups as they are, readable by
whoever can read the target. It takes no recipients. It needs `secrets.encryptionKeyFile`, so that the values of
Secrets stay encrypted, and funcd refuses it together with `secrets.previous.none`, which says that some of them may
not be.

## Read a backup without funcd

Each file of a backup is one age file, cut into parts of 8 MiB. Join the parts and decrypt them with an identity:

```sh
cat gen/<class>/<number>-<timeline>/metastore/part-* | age -d -i recovery.key > metastore
```

`manifest.yaml`, beside them, is not encrypted. It names the keys that the backup needs, and the size and the checksum
of each file.
