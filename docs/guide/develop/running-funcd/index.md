---
title: funcd
description: Start the funcd server, give it its settings in a file or in variables, and find every key and command it takes.
---

## Usage

funcd is the server: one binary that runs the control plane, the data plane and the Functions. With no configuration
file, it starts with every key at its default. `funcd --memory` keeps the platform's data in memory, so that it
is lost when funcd stops, which suits a test or a first try. funcd still writes some working files, such as its
sockets, under `storage.dataDir`.

With no `auth` keys, funcd accepts the built-in token `funcd-dev-token`, in the namespace `default`, and only on
loopback. To reach funcd from another machine, set `server.listenAddr` and `auth.credentials`, which the
[Spec](spec.md#funcdconfigyaml) tab describes.

## The configuration file

funcd reads its settings from one file, `funcdconfig.yaml`: the file that `--config` names, else the one that
`FUNCD_CONFIG` names, else `./funcdconfig.yaml`, else `/etc/funcd/funcdconfig.yaml`. The file is optional and sets
only the keys that differ from their defaults; a key that funcd does not know is an error. This file keeps the data on
disk, the KV data included, and runs each Function in containerd:

```yaml
apiVersion: funcd.io/v1alpha1
kind: FuncdConfig
server:
  listenAddr: 127.0.0.1:8080
  dataPlaneAddr: 127.0.0.1:8081
storage:
  mode: file
kvstore:
  engine: badger
runtime:
  mode: containerd
```

`storage.mode: file` keeps funcd's own data on disk, but the KV data lives in memory, and is lost when funcd stops,
unless `kvstore.engine` is `badger`.

[`examples/funcdconfig.yaml`](https://github.com/pyvvo/funcd/blob/main/examples/funcdconfig.yaml) shows every key
with its default, and the [Spec](spec.md) tab lists each one with its type, limits and variable.

Behind a proxy or a tunnel, `server.trustedProxies` names the hops whose word the edge takes for a request's client
address, which the rate limit's `clientIP` key, the access log and the `X-Forwarded-For` a backend gets use. This entry
trusts the engines of a tunnel add-on of kind `Tunnel`, which set `X-Real-IP` to the visitor, and this one a CDN's range,
whose `X-Forwarded-For` the edge walks from the right:

```yaml
server:
  trustedProxies:
    - addonKinds:
        - Tunnel
      header: X-Real-IP
    - cidrs:
        - 203.0.113.0/24
```

The first entry that matches the connection's peer decides, and with none the peer is the client. A backend gets the
client address alone in `X-Forwarded-For`, and none of the caller's own `X-Forwarded-For`, `Forwarded` or `X-Real-IP`.
No header sets the edge's scheme or host.

## Keys from the environment

Every key but `apiVersion`, `kind`, `auth.credentials` and `server.trustedProxies` also has a variable, which the Spec
tab names beside it:
`FUNCD_LISTEN_ADDR` sets `server.listenAddr`, for example. A variable that is set wins over the file, and a flag wins
over both:

```text
flag > FUNCD_* variable > funcdconfig.yaml > default
```

## Replace the key that encrypts Secrets

`secrets.encryptionKeyFile` names the key that encrypts Secret values on disk. The operator can replace it, or give a
first key to a server that stores its Secrets unencrypted, with one restart. funcd serves while it encrypts the stored
values again.

1. Write a new key of 32 random bytes to a file that only funcd's user can read. Before using it, copy it to the
   [escrow set](../disaster-recovery/platform-backup.md#keep-the-keys-that-a-restore-needs), away from the server.

   ```sh
   sudo install -m 600 /dev/null /etc/funcd/secrets-2.key
   head -c 32 /dev/urandom | sudo tee /etc/funcd/secrets-2.key > /dev/null
   ```

2. In `funcdconfig.yaml`, name the new key, and the key that it replaces as the previous one:

   ```yaml
   secrets:
     encryptionKeyFile: /etc/funcd/secrets-2.key
     previous:
       encryptionKeyFile: /etc/funcd/secrets-1.key
   ```

   For a server that had no key, set `none: true` under `previous` instead. With it, funcd refuses to start when a backup
   is unencrypted, since that backup would carry the values as they were.

3. Restart funcd, then look for the line of its log that says that the previous key can go. It comes seconds after the
   start, or later when there are many values:

   ```sh
   sudo systemctl restart funcd
   sudo journalctl -u funcd --since "5 minutes ago" | grep "nothing needs the previous key"
   ```

4. Remove `previous` from the file. funcd reads the file at its next start, which does not have to be now.

Keep a copy of the old key, away from the server, while `funcd restore list` shows its fingerprint under `SECRETS KEY`:
those backups need it. [Secrets](../../platform/services/secrets.md#how-the-key-is-replaced) explains what a change protects, and what a
leaked key asks for besides it.

When funcd refuses to start because a stored Secret needs another key, its message says which setting to correct. Put the
previous key back, and the change goes on.

## Back up and restore the server

The [platform backup](../disaster-recovery/platform-backup.md) copies the server's own data to a bucket or a directory,
encrypted for keys that stay off the server. After a loss, a bad upgrade or repeated crashes,
[Restore the platform](../disaster-recovery/platform-restore.md) brings the server back.

## As a service

On Linux, `sudo funcd install` installs funcd as a single systemd service, which manages containerd as its child, and
`sudo funcd uninstall` removes it again. [Install](../../get-started/install.md) walks through it. The service sets
`FUNCD_DATA_DIR=/var/lib/funcd` and `FUNCD_RUNTIME=containerd`, so `storage.dataDir` and `runtime.mode` of the
configuration file change nothing for it.

## Other commands

| Command | What it does |
| --- | --- |
| `funcd version` | Prints the build identity |
| `funcd install` | Installs funcd as a single systemd service |
| `funcd uninstall` | Removes the service that `funcd install` wrote |
| `funcd restore` | Lists, inspects and restores the platform's backup generations, offline; the restored platform starts held, as [Restore the platform](../disaster-recovery/platform-restore.md) explains |
| `funcd bench` | Runs the benchmark and sustainability harness |

The Spec tab lists every command with its flags.
