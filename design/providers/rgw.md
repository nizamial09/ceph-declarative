# Provider: RGW (`internal/resources/rgw/`)

> This is the reference provider and the **template** for new ones. A new provider
> (`smb`, `cephfs`, `nvmeof`, `rbd`) should create `design/providers/<provider>.md` with the same
> section headings: Overview · Protocol & Client Choice · Credentials & Endpoint Discovery ·
> Resource Kinds & Invariants · Reconciliation & Idempotency · Testing Strategy.

## Overview

The RGW provider reconciles RADOS Gateway logical resources against a ready cluster, in the
optional post-readiness `resources` stage. It claims four manifest kinds and reconciles them in a
fixed dependency order per endpoint:

1. `RGWAccount` — the IAM account itself.
2. `RGWAccountUser` — account root and non-root IAM users.
3. `RGWUser` — standalone (non-account) RGW users.
4. `RGWBucket` — S3 buckets, created after their owning user exists.

It plugs into the registry at `cmd/cephdecl/resources.go` and adds no branches to any core package.

## Protocol & Client Choice

Reconciliation uses the typed Admin Ops API client `github.com/ceph/go-ceph/rgw/admin` rather than
shelling out to `radosgw-admin` for the data path. Rationale:

- Typed requests/responses and error sentinels (e.g. `ErrNoSuchUser`, `ErrNoSuchKey`) instead of
  parsing CLI text, which makes idempotency diffs and not-found handling reliable.
- It is mockable behind a small interface, so the whole provider is unit-tested offline.

`radosgw-admin` is still used — but only as a **fallback** for the one-time `cephdecl-admin`
bootstrap (and a best-effort `zonegroup get` for placement discovery), invoked through
`clients.CommandRunner` (direct binary, or `cephadm shell` on immutable hosts) when the `mgr/rgw`
module path is unavailable. Three narrow interfaces keep this testable: `rgwAdminClient` (the subset
of the Admin Ops API the provider calls), `clusterCommander` (the raw mon/mgr + orchestrator queries
it needs, type-asserted from `env.ClusterClient`), and `rgwS3BucketCreator` (the S3 `CreateBucket`
seam, see below).

**Why S3 `CreateBucket` is paired with `rgw/admin`.** Bucket *creation* is not an Admin Ops
operation — the Admin Ops API can link, unlink, and inspect buckets but cannot create one. A bucket
is created by issuing an S3 `PutBucket` to the RGW data endpoint, so the provider uses
`github.com/aws/aws-sdk-go-v2/service/s3` (path-style, static credentials, the same discovered
endpoint URL and TLS-configured `*http.Client` as `admin.API`) solely for `CreateBucket`, and keeps
`rgw/admin` for existence checks (`GetBucketInfo`) and ownership linking (`LinkBucket`). The S3 call
sits behind the mockable `rgwS3BucketCreator` interface so bucket tests stay fully offline.

> Dependency note: `aws-sdk-go-v2` is already pulled in transitively by `rgw/admin` (request
> signing). The bucket data path makes `aws-sdk-go-v2/service/s3` and `.../credentials` **direct**
> dependencies; this is the deliberate cost of declarative bucket creation, not an accident.

## Credentials & Endpoint Discovery

- **Service account (`cephdecl-admin`).** The provider provisions a dedicated system user with
  exactly the caps it needs (`users=*;buckets=*;…;accounts=*`). On clusters created before account
  support, it detects a missing `accounts` cap and adds it in place. The primary path drives the
  `mgr/rgw` module over `librados`; if that command is unsupported it falls back to `radosgw-admin`.
  The access/secret keys are parsed into memory and never logged, returned in errors, or persisted
  (see [../05-security-and-secrets.md](../05-security-and-secrets.md)).
- **Endpoint & TLS discovery.** The provider selects a running RGW daemon from `orch ps` (optionally
  filtered to `rgw.<service_id>`), resolves its host address from `orch host ls` and bound port
  (IPv6 bracketed), and reads the service spec from `orch ls` to decide `http` vs `https`. For TLS
  it fetches the cluster root CA via `orch cert-store get cert cephadm_root_ca_cert` and trusts it,
  with explicit request timeouts; it never disables verification. One `admin.API` client is reused
  per discovered endpoint across all resources targeting that `service_id`.

## Resource Kinds & Invariants

| Kind | Required | Key invariants (at create) |
| --- | --- | --- |
| `RGWAccount` | `id` (`^RGW[0-9]{17}$`), `name` | `email` globally unique (case-insensitive); `max_*` limits `>= -1`. |
| `RGWAccountUser` | `uid`, `display_name`, `account_id` | `display_name` is an IAM UserName (`^[\w+=,.@-]+$`, no spaces); `tenant`/`service_id` must match its account. |
| `RGWUser` | `uid`, `display_name` | Standalone user; `(tenant, uid)` unique across both user kinds. |
| `RGWBucket` | `name`, `owner` | `name` obeys S3 rules (3–63 chars, lowercase `[a-z0-9.-]`, start/end alphanumeric, no `..`, not an IPv4); `(service_id, tenant, name)` unique. Optional Tier 1 config: `versioning`, `object_lock`, `quota` (see below). |

Optional `RGWBucket` configuration (all applied only at creation):

- `versioning`: `"Enabled"` or `"Suspended"`.
- `object_lock`: `enabled` (bool). An optional default retention rule needs `mode`
  (`"GOVERNANCE"`/`"COMPLIANCE"`) plus exactly one positive `retention_days` or `retention_years`;
  `enabled: true` alone (no rule) is valid. Any retention field with `enabled: false` is rejected, as
  is `versioning: "Suspended"` together with `object_lock.enabled: true` (Object Lock requires
  versioning to stay on).
- `quota`: at least one of `max_size` or `max_objects`. `max_size` is a byte-size scalar — a bare
  integer, `-1` (unlimited), or a unit-suffixed string (`B`, `KiB`…`PiB`, `KB`…`PB`), parsed with
  overflow checks. `max_objects` is `-1` or `>= 0`.

Cross-resource pre-flight (`Validate`): duplicate account `id`/`email`, account↔user `tenant` and
`service_id` consistency, and `max_users` capacity are all checked before any worker detaches.
A user referencing an `account_id` **not** declared in the manifest is allowed at validate time
(the account may pre-exist) and verified live during `Apply`. Likewise for buckets: when the `owner`
matches a user declared in the same manifest, the bucket's `tenant`/`service_id` must match the
owner's and the per-owner bucket count must not exceed the owner's `max_buckets`; an `owner` not
declared in the manifest is allowed (verified live via `GetUser` in `Apply`).

## Reconciliation & Idempotency

Provisioning is **create-if-absent** (v1). Existing cluster objects are never modified or deleted
from the manifest; in-place updates are **Planned / Future**
(see [../01-philosophy-and-scope.md](../01-philosophy-and-scope.md)).

- **Order:** `RGWAccount` → `RGWAccountUser` → `RGWUser` → `RGWBucket`, per endpoint. A reconciled
  account is cached (`accountVerifier`) so a dependent user's create-time check reuses it without a
  redundant `GetAccount`. Buckets run last so their owners exist before creation, regardless of
  manifest declaration order.
- **Create-if-absent:** `GetAccount`/`GetUser`/`GetBucketInfo` first. On not-found, create with the
  declared fields and count it as `created`. If it already exists, leave it untouched (for a bucket:
  no ACL, placement, versioning, Object Lock, ownership, or quota change), count it as
  `already exists`, and continue — so a re-run makes zero mutating calls. The provider holds no
  `Modify*`/`AddUserCap` methods.
- **New-bucket configuration order:** for a bucket that does not yet exist, the steps run strictly as
  (1) S3 `CreateBucket` (with `ObjectLockEnabledForBucket` when `object_lock.enabled`), (2) S3
  `PutObjectLockConfiguration` for the default retention rule (if a `mode` is set), (3) S3
  `PutBucketVersioning` — skipped when it would be a redundant `"Enabled"` under Object Lock, which
  already enables versioning, (4) for a keyless owner only, `GetBucketInfo` + `LinkBucket` to transfer
  ownership, and (5) `SetIndividualBucketQuota` (if `quota` is set). Steps 1–3 use the **same** S3
  client that created the bucket, so a keyless owner's bucket is fully configured *before* ownership
  moves off `cephdecl-admin`. The quota (step 5) reads the bucket's **live owner** via `GetBucketInfo`
  so it targets the correct identity — the account id for an account-owned bucket, the uid otherwise.
- **Pre-create check only:** before creating a new `RGWAccountUser`, the target account's existence
  and tenant are verified (an absent or tenant-mismatched account is a hard error). Before creating a
  new `RGWBucket`, the owner is verified via `GetUser` (respecting `tenant`); a missing owner is a
  hard error. When the resource already exists, nothing is checked or changed.
- **Keyed vs keyless bucket owners:** when the owner has S3 keys, the bucket is created directly with
  the owner's first key pair (it lands in the owner's tenant). When the owner is keyless, the bucket
  is created with the `cephdecl-admin` credentials, then `GetBucketInfo` reads back its `ID` and
  `LinkBucket` assigns ownership to the owner (tenant-qualified as `tenant$uid`). Key material is
  held only in memory and never logged.
- **Placement:** `placement_target`, when set, is sent as the S3 `CreateBucketConfiguration`
  `LocationConstraint` in the RGW form `<zonegroup_api_name>:<placement_target>`; the zonegroup api
  name is discovered best-effort (`radosgw-admin zonegroup get`) and falls back to the bare target.
  An empty `placement_target` omits the configuration entirely (default placement).
- **Not-found classification:** a missing account surfaces as `NoSuchKey` on current Ceph; a missing
  bucket as `NoSuchBucket` (or `NoSuchKey` on some versions). The provider treats the relevant
  `admin.Err*` sentinels (plus text fallbacks) as "create it".
- **Key semantics:** `generate_key` defaults to `true` on **create** only; keys of existing users
  are never rotated (there is no modify path).
- **Summary:** a concise combined stage summary omits zero-count types, e.g.
  `reconciled 1 RGW account (1 created), 2 RGW account users (1 created, 1 already exists), 1 RGW bucket (1 created)`.

## Read-Only Planning

`Plan` is the read-only counterpart to `Apply` for `cephdecl plan` (see
[../02-execution-model.md](../02-execution-model.md)). It classifies each declared resource in the
same logical order `Apply` uses — refined to list the account **root** user before non-root users:
`RGWAccount` → root `RGWAccountUser` → non-root `RGWAccountUser` → `RGWUser` → `RGWBucket`, per
service — and **never** creates `cephdecl-admin`, accounts, users, buckets, or anything else.

- **`ClusterExists: false` (Day-0):** every resource is projected as `create`
  ("cluster not yet bootstrapped") with concise non-secret `Details` (e.g. `account_root=true`,
  `object_lock=GOVERNANCE (30d)`, `quota=...`, `versioning=...`, `owner=...`). No cluster call is made.
- **Cluster up, target RGW service not running yet:** `discoverRGWEndpoint` finds no running daemon,
  so the service's resources are `create` ("RGW service not yet running").
- **RGW running, `cephdecl-admin` present:** the provider looks up `cephdecl-admin` **read-only**
  (via the `mgr/rgw` `rgw admin user info` query only — it never enables a module, adds caps, or
  creates the user), builds an Admin Ops client, and classifies each resource with a single
  read-only `GetAccount` / `GetUser` / `GetBucketInfo`: missing → `create` ("not found"), existing →
  `noop` ("already exists (untouched)"). A `noop` item carries no `Details` (the existing object is
  left untouched, so advertising its declared config would mislead).
- **RGW running, `cephdecl-admin` absent (or the read-only admin path unavailable):** the Admin Ops
  API cannot be reached without provisioning the admin credential, which `plan` must not do, so every
  resource is `unknown` ("cephdecl-admin not yet bootstrapped (read-only plan)").

Because v1 is strictly create-if-absent, `Plan` emits only `create` / `noop` / `unknown` and never
`configure`: `Apply` does not reconcile existing objects (no in-place updates, no policy attachment),
so `plan` honestly reports existing resources as untouched. Key material never appears in any item,
detail, or error.

## Testing Strategy

All tests are offline and `-race` clean, using in-package fakes for `rgwAdminClient`,
`rgwS3BucketCreator`, `clusterCommander`, `CommandRunner`, and a recording `ui.Reporter`. Coverage
spans: standalone and cross-resource validation (including S3 bucket-name rules and
owner/tenant/`service_id`/`max_buckets` consistency); `cephdecl-admin` bootstrap (reuse / create /
cap-upgrade / fallback) with assertions that keys never appear in output or errors; endpoint & TLS
discovery (filter, missing daemon, CA configuration, IPv6); and reconciliation (create,
existing-left-untouched even when declared fields differ, missing/tenant-mismatched account errors on
create, bucket creation via keyed and keyless owners with ownership linking, missing-owner errors,
and ordering with resources declared out of dependency order). Tier 1 bucket options add: a
table-driven byte-size parser suite (binary/decimal units, `-1`, overflow, malformed input); valid
and invalid `versioning`/`object_lock`/`quota` combinations; and Apply-order assertions over a shared
cross-component call log (existing bucket skips every config call; keyed owner runs
`CreateBucket → PutObjectLockConfiguration → SetIndividualBucketQuota`; keyless owner runs
`CreateBucket → PutObjectLockConfiguration → LinkBucket → SetIndividualBucketQuota`; standalone
versioning calls `PutBucketVersioning`; quota resolves an account-id owner from the live bucket).
Read-only `Plan` coverage adds: Day-0 projection (all `create`, correct ordering and non-secret
details, zero cluster calls); RGW-not-running projection; a live-cluster mix of `create`/`noop` with
an existing `cephdecl-admin`; and a live cluster **without** `cephdecl-admin` that asserts `Plan`
returns `unknown` and never builds an Admin Ops client, creates the admin, or issues any mutating
call. No test touches a live cluster.
