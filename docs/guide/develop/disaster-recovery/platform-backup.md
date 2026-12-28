---
title: Back up the platform
description: Turn on the backups of a funcd server, encrypt them for keys that stay off the server, and keep the keys that a restore needs.
---

## Usage

A funcd server copies its own data to an S3 bucket or a directory, once an hour by default: every object of the API,
the progress of the WorkflowRuns, and the events that no Sensor could deliver
([how it works](../../platform/disaster-recovery.md#platform-backup)). The KV data and the files of the Buckets go to
the same place. A platform backup holds no SQL database, no volume of a Function and no storage of an add-on object:
only a [BackupSchedule](index.md) of their namespace copies those.

funcd encrypts each backup with [age](https://github.com/FiloSottile/age/blob/main/README.md) for two or more public
keys, its **recipients**. The private key of each one, its **identity**, stays off the server, so funcd cannot read
the backups that it writes.

The steps need the `age` commands on a machine other than the server,
[funcdctl](../../get-started/install.md#install-funcdctl) on that machine and on the server, root access to the
server, a bucket that survives the loss of the server, such as one of another provider, and the token of an admin: one
that [`auth.credentials`](../running-funcd/spec.md#funcdconfigyaml) gives the role `admin`. The built-in token is no
admin.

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

   Allow this key pair to list the bucket and to put objects, but not to read or delete them, so that a stolen server
   cannot read its backups. The
   [backup lifecycle guide](https://github.com/pyvvo/funcd/blob/main/examples/backup-lifecycle.md#the-box-credential-backupcredentialsfile)
   shows the policy. A stolen server can still put an object over an existing one. Turn on versioning for the bucket,
   which then keeps the earlier version for as long as its lifecycle rules say: one day with the rules of that guide.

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

   `target` is an `s3://` URL. An S3 server that is not AWS also needs its address in the URL, as `endpoint=<URL>`,
   and `use_path_style=true` when it does not give each bucket a host name of its own. `target` can also be `file:///`
   and the absolute path of a directory on another disk, which takes no `credentialsFile`. `kvstore` keeps the KV data
   on disk and copies it to the same target, every 30 seconds by default. The KV data includes the values of Secrets
   of type [`Store`](../services/secrets/index.md#keep-a-value-that-a-function-writes). funcd also copies the files of
   the Buckets there, once an hour by default, as long as it keeps them on the server.

4. Restart funcd, which makes the first backup at once. A server whose `kvstore.engine` was `memory`, the default,
   loses its KV data at this restart, as at any other:

   ```sh
   sudo systemctl restart funcd
   ```

   On the server, set `FUNCD_TOKEN` to the admin's token. Repeat this command until `lastSuccessTime` is there for the
   server's own data, for `blob` and for `kv`:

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

   When one of them does not appear within a minute, the log shows the cause:

   ```sh
   sudo journalctl -u funcd | grep -E "(backup|mirror) .*failed"
   ```

   `rpoRisk` is `true` until a recent backup has been [verified](#verify-the-backups).

funcd deletes nothing on the target. At its start it logs one expiry rule for each prefix, on the lines that contain
`set one lifecycle expiry`. Set these rules on the bucket, as the
[backup lifecycle guide](https://github.com/pyvvo/funcd/blob/main/examples/backup-lifecycle.md#s3-lifecycle) shows.
The log leaves out the `prefix` of the target, `prod/` here, which each rule needs in front.

## Keep the keys that a restore needs

A restore also needs keys that only the server holds. Keep a copy of them, the **escrow set**, away from the server
and from every backup target:

```text
escrow/
├── secrets/    each Secrets key that a kept backup names, under any file name
├── master/     each master secret that a kept backup names, under any file name
├── config/     a copy of /etc/funcd: funcdconfig.yaml and the files that it names
└── tls/        the certificate that funcd created for itself, when it serves HTTPS
```

- The **Secrets key** is the file that `secrets.encryptionKeyFile` names. It encrypts the values of the Secrets, in
  the backups too. A server that does not set it has no such key.
- The **master secret** is the file that `s3gateway.masterSecretFile` names, else `s3gateway/master.key` in the data
  directory. funcd derives from it the S3 key pairs of Functions and Lakes and the tokens that open Lakes. It creates
  the file also while the S3 gateway is off.

These commands create the set on a server that `funcd install` set up, whose data directory is `/var/lib/funcd`:

```sh
umask 077
mkdir -p escrow/secrets escrow/master escrow/config
sudo cat /etc/funcd/secrets-1.key > escrow/secrets/secrets-1.key
sudo cat /var/lib/funcd/s3gateway/master.key > escrow/master/master.key
sudo cp -r /etc/funcd/. escrow/config/
sudo chown -R "$(id -u)" escrow
```

When `server.tls.enabled` is `true`, run `sudo cp -r /var/lib/funcd/tls escrow/` before the last command. Also keep
each file that `funcdconfig.yaml` names outside `/etc/funcd`, with its path.

Move the folder off the server, and create it again after each change of the configuration or of a key. Keep the
earlier files of `secrets/` and `master/`, since older backups need them. A restore finds a key by its
**fingerprint**, which funcd computes from the exact bytes of the file. At each start, funcd logs the fingerprints of
its keys on the lines `backup keys`. Copy each key file as it is: an editor that adds a newline changes the
fingerprint.

## Verify the backups

`funcdctl backup verify` reads the newest backup of the server's own data, which funcd calls a **generation**, from
the target. It compares each file with its checksum, decrypts all of it, and looks up its keys in the escrow set. Run
it on a machine other than the server. `restore-credentials` holds another key pair, in the same form as
`backup-credentials`. It can list and read the target and put objects under `gen/verified/`, as
[this policy](https://github.com/pyvvo/funcd/blob/main/examples/backup-lifecycle.md#the-restore-and-verify-credential)
allows:

```console
$ funcdctl backup verify --target 's3://funcd-backups?region=eu-west-1&prefix=prod/' --credentials-file restore-credentials --identity operator.key --escrow escrow
generation 1 verified: 2 records, keys found in the escrow set; pinned under gen/verified/
```

It copies the backup under `gen/verified/`, where funcd finds it: `rpoRisk` returns to `false`, and turns `true` again
once the newest verified backup is older than `backup.objectives.rpo`, 2 hours by default. Run the command from a
timer, every 30 minutes with the default settings: half the difference between `backup.objectives.rpo` and
`backup.interval`.

The command reads neither the KV data nor the files of the Buckets. Only a
[rehearsal](platform-restore.md#rehearse-a-restore) shows that a restore of all of them works, and how long it takes.

## Replace a key

Keep an identity or a key as long as a kept backup names it.

| Key | How to replace it | The backups from before |
| --- | --- | --- |
| An identity | Create a new one of the same type as the one that stays. With a recent release of age, `age-keygen -pq=false` creates an X25519 key. Put its public key in the recipients file in place of the old one, and restart funcd. | They stay encrypted for the old recipients, since funcd cannot read them. Keep the old identity until they expire. |
| The Secrets key | Follow [Replace the key that encrypts Secrets](../running-funcd/index.md#replace-the-key-that-encrypts-secrets), and add the new key to `escrow/secrets/`. | They need the old key. Keep it while `funcd restore list` shows its fingerprint under `SECRETS KEY`. |
| The master secret | funcd has no rotation for it. When it is lost, a restore with [`--new-master-secret`](platform-restore.md#give-a-backup-its-keys) goes on without it. | They name the old one. |
| A certificate or a setting | Change it, and copy it to the escrow set again. | They do not hold it. |

## Store the backups without encryption

[`backup.encryption.none: true`](../running-funcd/spec.md#funcdconfigyaml) stores the backups as they are, readable by
whoever can read the target. It takes no recipients. It needs `secrets.encryptionKeyFile`, so that the values of
Secrets stay encrypted, and funcd refuses it together with `secrets.previous.none`, which says that some of them may
not be.

## Read a backup without funcd

The target keeps the server's own data under `gen/`, the KV data under `kv/` and the files of the Buckets under
`blob/`, each after the target's prefix. A file of a generation is one age file, cut into parts of 8 MiB. Download the
parts, join them, and decrypt them with an identity:

```sh
cat prod/gen/weekly/0000000001-bbe35c3ef0937cd0/metastore/part-* | age -d -i recovery.key > metastore
```

The result is a binary file that holds each object as JSON. With a Secrets key, the Secrets in it stay encrypted.
Without one, their values are readable. `manifest.yaml`, in the folder of the generation, is not encrypted. It names
the keys that the backup needs, and the size and the checksum of each file.
