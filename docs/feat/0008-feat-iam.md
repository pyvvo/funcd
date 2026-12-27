# FEAT-0008: IAM — identity & access management (managed identities + roles)

- **Status**: Active (living document — the tracking table updates as ADRs progress)
- **Date**: 2026-07-14
- **Deciders**: green-0-rabbit
- **Defines**: an **IAM epoch** — a first-class **identity + role** model over the existing Cedar PDP
  ([ADR-0074](../adr/0074-cedar-authorization-resource-access.md)) and capability framework
  ([ADR-0116](../adr/0116-capability-authorization-framework.md)). It fills the **reserved `Grant`
  IAM placeholder** ([api/types/v1alpha1/grant.go](../../api/types/v1alpha1/grant.go): *"KindGrant remains
  registered for a future IAM ADR to fill"*) and generalizes the per-capability owner/binding grant
  spelling into a uniform, **Azure-RBAC-shaped** surface (managed identity · role definition · role
  assignment · scope). Positioned **alongside FEAT-0002 (V2 hardening)**; **not** part of v1.1 (FEAT-0001).

## Initial need

funcd's owner/grantee concept recurs across kinds but is **hard-typed to `Function` and re-spelled per
capability**: `BucketPrefix.owner` (blob single-writer), `KVStore…owner` (kv single-writer),
`Function.spec.bindings.links` (invoke), `spec.bindings.blob`/`spec.bindings.kv` bindings (read grants). Each is "a named principal
granted a relationship to a resource," but the *principal* side can only ever be a `Function`. Two gaps
follow, both surfaced dogfooding the releve-lakehouse example under `funcdctl dev`:

- **No external principal can own or be granted anything.** A workflow's input drop prefix (`landing`)
  has no in-platform owner, and an external `aws s3 cp` authenticates as an `S3Identity`, which the
  Function-only `owner` can never match — so the seed is denied. The current stopgap is a **dev-only
  relaxation** ([ADR-0128](../adr/0128-funcdctl-dev-interpreter-config-and-seedable-writes.md)
  `WithDevS3RelaxedWrites`) that drops the single-writer forbid locally. This epoch is the **prod-safe
  fix**: a declarative external identity that can be granted write.
- **Grants are not composable or nameable.** There is no way to define a reusable permission set (a
  *role*) and assign it to a principal at a *scope* — every grant is an implicit, per-capability special
  case. Azure's clean `role definition` / `role assignment` / `scope` separation fits funcd because funcd
  already has the **namespace** as the intermediate scope (Azure's clean point that AWS lacks) and a
  Function identity that already **dies with its Function** (a system-assigned managed identity).

A feasibility spike (2026-07-14) proved the model lands cleanly on the existing engine: the crux — the
single-writer **write** case — works by generalizing the Cedar forbid's `owner` (a single `Function` ref)
to a type-agnostic **`writers` set** materialized from role assignments; on real cedar-go an external
`S3Identity` granted the writer role writes, an unassigned one is denied, and a `Function` owner still
writes (back-compat).

## How this document works

This file captures **what** this capability set must contain — high level only. The **how** (the
`Identity` reconciler + credential issuance, the `Role`/`RolesAssignment` → Cedar compilation, the
generalized single-writer forbid, the `principalUID` wiring) lives in ADRs (`docs/adr/`, process in
[ADR-0000](../adr/0000-adr-process.md)). Feature status:
`idea → adr → accepted → reviewing → implemented`.

## Features

Build order runs by dependency: **F100 lands first** (the identity principal + its credential every
assignment names), then **F101** builds the role/assignment/scope grant layer on top of it. **F102** then brings the lake
serving layer's **per-caller** identity (was a single shared Quack token — no principal, no PEP on the query
path) under the same role model, for **external** callers via the ingress gateway (ADR-0137).
**F147 to F150** come from the infrastructure epoch ([FEAT-0012](0012-feat-infrastack.md)): F147 makes people
principals, F148 and F149 build on it, and F138 there needs all three. F150 is an idea. **F235** puts a workload's
Secret reads under the same policies as its KV, blob and SQL reads, and **F236** lets a Function write the
Secrets it owns. **F237** places F235's registry rows by chapter.

| # | Feature | Builds on | ADR(s) | Status |
|---|---------|-----------|--------|--------|
| F100 | **Managed identity (`Identity`)** — a first-class principal generalizing the Function-only owner/grantee: **system-assigned** (a Function's identity, dies with it — the existing implicit case) and **user-assigned / external** (a declarative `Identity` resource, shared, namespace-scoped, that a **non-funcd** caller authenticates as). A user-assigned `Identity` **issues a credential** — a revocable/rotatable keypair (S3 SigV4) written to an owned `Secret` and registered in the S3 gateway's `ExternalKeys` store (today a wired-but-`nil`, unpopulated seam) — so an external service can present it. The typed `{kind, name}` principal reference (`Function` \| `Identity`) makes the owner/grantee side no longer Function-only. **Default-deny preserved:** an identity with no assignment grants nothing. | [ADR-0085](../adr/0085-s3-in-platform-identity-funcd-keypair.md)/[ADR-0088](../adr/0088-add-on-provider-s3-identity.md) (the S3Identity principal + keypair it makes first-class) · [ADR-0116](../adr/0116-capability-authorization-framework.md) (the principal/capability registry) · [ADR-0003](../adr/0003-resource-model-and-api-typing.md) (resource model) | [ADR-0135](../adr/0135-managed-identity.md) | implemented |
| F101 | **Roles + role assignments (`Role`, `RolesAssignment`)** — a reusable permission set (`Role` = a named set of funcd actions; **built-in** `Blob Data Reader/Writer`, `KV Data Reader/Writer`, `Reader/Contributor/Owner`, `Function Invoker`, plus custom) assigned to a principal at a **scope** (namespace or resource) via a single `RolesAssignment` (many `(principal, role, scope)` entries in one object — no per-role sprawl). Read/query/invoke grants **compile to Cedar permits** (the `EgressPolicy`→Cedar precedent); the single-writer **write** case **generalizes the forbid**: `resource.owner` (one `Function` ref) becomes a type-agnostic **`writers` set** materialized from writer-role assignments (the current owner = one built-in writer entry — back-compat), satisfied by an assigned external `Identity`. Existing `spec.bindings.blob`/`spec.bindings.kv` bindings become **sugar** for an implicit `RolesAssignment` on the Function's system-assigned identity. **Default-deny, fail-closed** unchanged. | F100 (the principal it grants) · [ADR-0074](../adr/0074-cedar-authorization-resource-access.md)/[ADR-0116](../adr/0116-capability-authorization-framework.md) (the Cedar PDP + `EgressPolicy`→Cedar compile precedent) · [ADR-0080](../adr/0080-s3-protocol-frontend-blob-substrate.md) (the blob single-writer forbid it generalizes) · [ADR-0073](../adr/0073-kv-bindings-and-subdomains.md) (the bindings it subsumes) | [ADR-0136](../adr/0136-roles-and-role-assignments.md) | implemented |
| F102 | **Per-caller `lake::query` RBAC** — brings the `Lake` (Quack/DuckLake) query path under the **same per-caller, per-query Cedar PEP as blob/kv/S3**, for **BOTH** caller classes, via **one lake PEP proxy** fronting the engine (the S3-gateway shape). A caller presents a **per-caller lake token** — a **derived per-function** token (internal, the ADR-0085 `DeriveKeypair` analog) or a **minted per-`Identity`** token (external, the ADR-0088 `IdentityAccessKey` analog) — the proxy resolves it to a principal, runs `lake::query`, and swaps it for the shared engine token (the **engine unchanged**). Internal functions reach the proxy via a **node-private listener** (`spec.bindings.lake` binding ⇒ a `builtin_lake.cedar` permit — now **enforced**, not just injection); external callers via an **ingress `Route`** + a `RolesAssignment`. `lake::query` is **read-shaped** → a Cedar **permit** (parity with `s3::read`); built-in roles `Lake Query Reader`/`Lake Contributor` + a `Lake` scope. **Supersedes ADR-0091's V1 query enforcement** (shared token, direct-to-engine, no PEP) — delivering its deferred V2 grant. Live-spike-proven (Quack proxies over HTTP/1.1; the token is a length-prefixed handshake-body field; PEP + length-fixed token swap works). | F100 (the `Identity`) · F101 (the `Role`/`RolesAssignment` grant) · [ADR-0085](../adr/0085-s3-in-platform-identity-funcd-keypair.md)/[ADR-0088](../adr/0088-add-on-provider-s3-identity.md) (the S3 gateway it mirrors) · [ADR-0086](../adr/0086-catalog-query-provider-ducklake-duckdb-quack.md)/[ADR-0091](../adr/0091-function-catalog-consumer-binding.md) (lake provider + binding, V1 enforcement superseded) · [ADR-0013](../adr/0013-gateway-ingress-httputil-primary.md)/[ADR-0110](../adr/0110-route-v2-declarative-edge-exposure.md) (ingress + Route) | [ADR-0137](../adr/0137-per-caller-catalog-query-rbac.md) (internal path) · [ADR-0138](../adr/0138-external-catalog-ingress-and-route-aggregation.md) (external edge — opt-in `spec.ingress` → Route-v2 node-private Upstream backend + edge aggregator → PEP proxy) (+ [ADR-0153](../adr/0153-catalog-token-carries-its-owner.md) — token carries its owner) (+ [ADR-0176](../adr/0176-one-collision-rule-for-every-edge-source.md) — one collision rule) | lake RBAC: implemented · token owner: implemented · collision rule: implemented |
| F147 | **People as principals**: a person who calls the API with a token ([ADR-0171](../adr/0171-static-credential-list.md)) is a principal that policies can name, with the role the token gives, and a team's policies apply to the people working in its namespace. A decision can use facts about the request, such as the params a run overrides. **Why**: policies name only workloads today (`Function`, `Lake`, `S3Identity`, `Identity`), so a person has no principal and Cedar denies any check for them; no rule can say who may approve a change. The approvals of [FEAT-0012](0012-feat-infrastack.md) (F138) need it first, and so does any rule about people. | F100 · [ADR-0171](../adr/0171-static-credential-list.md) (static tokens) · [ADR-0177](../adr/0177-a-policy-governs-only-its-namespace.md) (a Policy governs only its namespace) | — | idea |
| F148 | **Policies on control-plane actions**: an action on a control-plane object, such as starting, approving or cancelling a Job run, or setting a Job to `bypass` ([FEAT-0012](0012-feat-infrastack.md)/F138), can be decided by policies once RBAC allows it, including the policies of the object's namespace. Policies only narrow what RBAC allows. **Why**: RBAC alone decides control-plane writes, by role and namespace; some actions need finer rules, such as no self-approval, or destructive changes approved only by a named person. | F147 · [ADR-0018](../adr/0018-api-server-authn-rbac-admission.md) (RBAC) · [ADR-0074](../adr/0074-cedar-authorization-resource-access.md) (Cedar) · [ADR-0116](../adr/0116-capability-authorization-framework.md) (capabilities) | — | idea |
| F149 | **Who changed an object**: the platform records which person wrote each generation of an object. **Why**: an object records no writer today, so a rule that forbids approving one's own change cannot apply to a run started by a spec change ([FEAT-0012](0012-feat-infrastack.md)/F138). | F147 · [ADR-0018](../adr/0018-api-server-authn-rbac-admission.md) | — | idea |
| F150 | **Cluster-scoped Policies**: an admin writes rules that hold in every namespace and that developers cannot edit. An open question since [ADR-0074](../adr/0074-cedar-authorization-resource-access.md), recorded here as an idea; not built yet. **Why**: a developer can write and delete its namespace's Policies, so a team rule binds only the developers who leave it alone. | [ADR-0074](../adr/0074-cedar-authorization-resource-access.md) · [ADR-0177](../adr/0177-a-policy-governs-only-its-namespace.md) | — | idea |
| F235 | **Policies decide Secret reads**: whether a workload may read a Secret it binds is decided for each Secret by its namespace's policies, as its KV, blob and SQL reads are: a Function's `ctx.secret` reads and its readiness, a Lake's engine before it starts. A bound Secret stays readable unless a policy says otherwise, and a workload a policy held is ready again once the policy goes. A person's reads of Secrets through the API keep their roles. **Why**: every Function of a namespace reads its Secrets as the namespace itself today, so no policy can stop one Function from reading one Secret ([ADR-0249](../adr/0249-ctx-secret-reads-from-funcd.md) Consequences); [ADR-0074](../adr/0074-cedar-authorization-resource-access.md) left secrets as a follow-on, the last one not built. | F101 · [ADR-0074](../adr/0074-cedar-authorization-resource-access.md) (Cedar) · [ADR-0076](../adr/0076-cedar-kv-read-binding-grant.md) (a binding grants the read) · [ADR-0249](../adr/0249-ctx-secret-reads-from-funcd.md) (`ctx.secret`) · [ADR-0215](../adr/0215-built-in-health.md) (readiness) | [ADR-0321](../adr/0321-cedar-decides-each-secret-a-workload-reads.md) | implemented |
| F236 | **A Function writes the Secrets it owns**: a Function can write a value under a key of a Secret it owns, through `ctx.secret`, and only the Secret's owner, or a principal a writer role names, may write it, as for KV, SQL and Bucket prefixes; built-in roles name a Secret's readers and writers, as they do for KV and SQL. Reads stay as F235 decides. **Why**: `ctx.secret` only reads and a Secret has no owner, so a Function that refreshes a credential, such as an OAuth token, cannot keep it as a Secret. | F235 · [ADR-0249](../adr/0249-ctx-secret-reads-from-funcd.md) (`ctx.secret`) · [ADR-0233](../adr/0233-sql-access-from-functions.md) (an owner and writer roles) · [ADR-0136](../adr/0136-roles-and-role-assignments.md) (writer roles) | [ADR-0327](../adr/0327-a-function-writes-the-secrets-it-owns.md) | implemented |
| F237 | **Each Secret-read rule is told in the chapter of what it holds**: the behavior registry tells a Function's forbidden Secret in the Secrets chapter, the security chapter's before ADR-0327, and a Lake's in the Lake's chapter, each within its chapter's size cap. **Why**: F235's one row for both overran the security chapter's cap, and a Lake's other holds are told in its own chapter. | F235 · [ADR-0313](../adr/0313-one-place-says-what-the-platform-does-and-who-decided-it.md) (the registry) | [ADR-0322](../adr/0322-a-lakes-forbidden-secret-is-told-in-the-lakes-chapter.md) | implemented |
| F240 | **Each language's Secret client names its calls as its KV and Blob clients do**: a Function deletes a key of a Secret it may write with the same call it deletes a KV key or a Blob object with, in each language. **Why**: F236's first contract gave TypeScript a name its KV and Blob clients do not use. | F236 · [ADR-0327](../adr/0327-a-function-writes-the-secrets-it-owns.md) | [ADR-0328](../adr/0328-the-typescript-secret-client-deletes-with-del.md) | implemented |
| F284 | **A place for the secrets that workloads create**: a Function or a Job keeps the secrets it creates at run time, such as one token per connected account, in a Secret made for that, which starts empty; people write the Secrets that configure, and no workload changes those. What a workload wrote survives an apply, a deploy and a restart, is encrypted at rest, is protected from a delete, and is in the namespace's backups, as the data of the other stores. **Why**: today a Secret a workload writes loses those keys when a person applies its manifest again, is deleted with no check and is in no namespace backup, and a KVStore keeps them in plaintext, open to roles that open no Secret. | F235 · F236 · F240 · [ADR-0327](../adr/0327-a-function-writes-the-secrets-it-owns.md) | [ADR-0379](../adr/0379-a-secret-of-type-store-holds-what-workloads-write.md) | implemented |
| F285 | **The operator replaces the key that encrypts Secrets**: the server gets another key, or its first one, while workloads go on reading and writing; every stored Secret value moves to the new key by itself, the backups say which key they need, and the platform says when the old one is no longer needed. **Why**: today the key can never change, so one that leaked stays in use, and a server that began without a key keeps its Secrets in plaintext for good. | F284 · [ADR-0022](../adr/0022-secrets-service.md) (the one platform key) · [ADR-0204](../adr/0204-backup-encryption-and-key-escrow.md) (keys in backups and in escrow) | [ADR-0380](../adr/0380-the-operator-replaces-the-secrets-key-while-funcd-serves.md) | implemented |

## How it lands on funcd (high level)

An `Identity` resource reconciles into an owned `Secret` carrying an issued keypair and a registration in
the S3 gateway's `ExternalKeys` store; an external SigV4 caller then resolves (via the existing
`principalFor`) to `Identity::"<ns>/<key>"`. A `RolesAssignment` compiles, per entry, into either a Cedar
**permit** (read/query/invoke) or a contribution to a resource's materialized **`writers` set** (the
single-writer write path), landing in the same `PolicySource → compile()` stream the egress policy already
uses. `Role` is a pure value-type defining the action set a `RolesAssignment` names. No new dependency; the
Cedar engine, the capability registry, and the resource hierarchy are reused, not rebuilt.

## Out of scope (this epoch)

- **Per-caller identity on the lake serving (Quack) layer** — greenfield (no principal, no PEP on the
  query path today; a single shared token). A dedicated follow-on ADR.
- **Assume-role / trust policies / short-lived vended credentials** (Iceberg-REST / Unity-Catalog style) —
  funcd identities are **bound**, not assumed. Deferred to a multi-tenant V2 story.
- **Self-service delegation / permissions boundaries** — funcd V1 is single-operator; not needed.
- **Federated workload identity (OIDC)** — external CI/CD federation, a later item.
