---
paths:
  - "e2e/**"
  - "scripts/lanes.yaml"
  - "examples/funcdconfig.yaml"
  - "internal/platform/config/**"
  - "internal/kvstore/**"
  - "internal/services/kv/**"
  - "cmd/funcd/**"
---

# KV durability

- `kvstore.engine` is `memory` unless a config sets it: `storage.mode: file` keeps the metastore on disk, not the KV
  data. A lane, test, example or deployment whose KVStore data must outlive a funcd restart sets
  `kvstore.engine: badger`.
- Before calling a key lost across a restart a funcd defect, read the run's config for `kvstore.engine`. On 2026-12-20
  the back-channel lane's kept sign-outs vanished at funcd's restart for this reason alone, and three debug runs went
  into finding it.
