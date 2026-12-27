---
title: Secrets
description: Values that people configure and values that workloads write, each read and write by a workload decided by Cedar.
---

![A Function's ctx.secret get or list call goes to its local API, which asks Cedar whether the Function may secret::read each Secret that it binds. On allow, funcd resolves the bound Secrets from the metastore, and on deny the read is refused with 403](../../assets/secrets.drawio.svg)

A Secret holds named values in a namespace, and its type says who writes them:

- A **config Secret**, the default type `Opaque`, holds the values that people write in its `spec.data`, such as an API
  key. No workload changes it.
- A **Store** holds the values that Functions and Jobs write at run time, such as the tokens of each person who signed
  in. It starts empty, and its manifest holds no value, so applying the manifest again, or deploying the App that defines
  it, changes none.

A Function names the Secrets that it reads in `spec.bindings.secret`, and a Workflow step, a Job and a Lake bind Secrets
the same way. A Function reads the values with `ctx.secret` through its local API, so they never reach the worker's
environment. Each read asks funcd, with no cache: a changed value shows at the next read, without a restart. A read that
names a Secret returns one of its keys, or lists its keys under a prefix. A read that names none resolves every config
Secret that the Function binds, and when two of them hold the same key, the later Secret's value wins. It opens no Store.

A Function or a Job writes a key of a Store that it binds, or removes one, when it is the Store's owner or a role allows
it to write the Store. Each write is one write of funcd's KV engine, and every Function that binds the Store sees it at
its next read.

Each read asks Cedar whether the Function may `secret::read` each Secret that it binds. The built-in policy
`secret-read-binding` allows a bound Secret. The built-in roles `Secret Data Reader` and `Secret Data Writer` also
hold `secret::read`, but a read names only the Secrets that the Function binds, so neither role lets it read more.
Each write asks Cedar whether the Function may `secret::write` the Store: the built-in policy allows only the Store's
owner and the principals that a role such as `Secret Data Writer` names. A config Secret has no owner, and no role makes
a workload its writer. A namespace Policy can forbid a read
or a write of a Secret. After a forbid of reads, each of the Function's next reads fails with 403, even for a key that
another Secret holds, and its workers stop being ready within `runtime.supervisionPeriod` (10 s by default). With no
ready worker, the Function is `Degraded` and its calls wait. Once the forbid goes, the next check makes the workers
ready again. A forbid of writes refuses each write with 403, and leaves the workers ready.

## Where the values are kept

funcd stores config Secrets in the metastore. It encrypts them at rest when `secrets.encryptionKeyFile` names a key
file. Without one, it stores them unencrypted and logs a warning at startup. People read and write them through the API,
where RBAC decides, as for every other kind.

A Store's values live in funcd's KV engine, one record for each key, and each value is encrypted with the same key
file. A value opens only under the key that it was written to, so a record moved to another key does not open. Nobody
reads a value through the API, funcdctl or the log; the names of the keys are not encrypted and can appear in the log.

A server that stores to disk accepts a Store's values only when it can keep them safely: the KV engine must be the
durable one, and a key file must be set. Until then, the Store is `Pending`, and each read or write of it fails with 503
and the reason. An operator can allow unencrypted Stores in funcd's configuration: funcd then logs a warning at startup,
and each Store shows the condition `Encrypted=False`.

A Store has the protections of the other stores. funcd refuses to delete one that a workload binds or that holds keys,
moves the values of a Store with no object into the quarantine instead of deleting them, limits its size with a quota,
and copies it in the namespace's Backups. A copy holds the values encrypted for the schedule's recipients, and a Restore
encrypts them again with the key file of the server that it runs on.

## How the key is replaced

The operator can give the server another key, or its first one, while workloads go on reading and writing. Until the
change ends, funcd's configuration names two keys: the current one, which encrypts every write, and the previous one, or
the fact that there was none. funcd opens a value that either of them wrote.

After the start that loads this configuration, funcd encrypts each stored value again with the current key, while it
serves: the config Secrets, the values of the Stores and those in the quarantine. No object changes, so no worker and no
engine restarts for it. A workload's write in the meantime is already under the current key, and it stays. When nothing
needs the previous key, funcd logs it, and the operator removes that key from the configuration. A stop in the middle
loses nothing: the next start goes on.

funcd refuses to start while a stored value needs a key that the configuration does not name. The message says which
setting to correct, and when a Store's value needs the key, it gives the key's fingerprint. A value that was damaged, so
that no key opens it, keeps the change from ending until a workload writes or deletes it; the log names it.

A change protects what is written from then on. The database files and the backups from before can still hold a value
under the previous key, or unencrypted, until the files are compacted and the backups expire. After a key has leaked,
the operator therefore also replaces the values themselves, such as the API keys and the tokens.

## A Lake's Secrets

![The Lake reconciler asks Cedar, as the Lake, whether it may secret::read each Secret that the Lake binds. On allow, the Lake's engine starts with the values, and on deny the Lake is held](../../assets/secrets-lake.drawio.svg)

A Lake's engine reads its Secrets, such as its `QUACK_TOKEN`, from its environment when it starts. The Lake
reconciler therefore asks Cedar, as the Lake, whether it may `secret::read` each Secret that the Lake binds, and it
asks again on each of its passes. A forbid holds the Lake in `Pending` with the reason `BindingResolveFailed`, and it
stops an engine that runs. funcd asks again every `controller.referentPollInterval` (2 s by default), and once the
forbid goes, the engine starts with the values. A Store that cannot be read for a while stops no engine that runs: the
engine keeps its values, and one that has not started waits.
