# Provider: RGW (`internal/resources/rgw/`)

> This is the reference provider and the **template** for new ones. A new provider
> (`smb`, `cephfs`, `nvmeof`, `rbd`) should create `design/providers/<provider>.md` with the same
> section headings: Overview · Protocol & Client Choice · Credentials & Endpoint Discovery ·
> Resource Kinds & Invariants · Reconciliation & Idempotency · Testing Strategy.

## Overview

The RGW provider reconciles RADOS Gateway logical resources against a ready cluster, in the
optional post-readiness `resources` stage. It claims three manifest kinds and reconciles them in a
fixed dependency order per endpoint:

1. `RGWAccount` — the IAM account itself.
2. `RGWAccountUser` — account root and non-root IAM users.
3. `RGWUser` — standalone (non-account) RGW users.

It plugs into the registry at `cmd/cephdecl/resources.go` and adds no branches to any core package.

## Protocol & Client Choice

Reconciliation uses the typed Admin Ops API client `github.com/ceph/go-ceph/rgw/admin` rather than
shelling out to `radosgw-admin` for the data path. Rationale:

- Typed requests/responses and error sentinels (e.g. `ErrNoSuchUser`, `ErrNoSuchKey`) instead of
  parsing CLI text, which makes idempotency diffs and not-found handling reliable.
- It is mockable behind a small interface, so the whole provider is unit-tested offline.

`radosgw-admin` is still used — but only as a **fallback** for the one-time `cephdecl-admin`
bootstrap, invoked through `clients.CommandRunner` (direct binary, or `cephadm shell` on immutable
hosts) when the `mgr/rgw` module path is unavailable. Two narrow interfaces keep this testable:
`rgwAdminClient` (the subset of the Admin Ops API the provider calls) and `clusterCommander` (the
raw mon/mgr + orchestrator queries it needs, type-asserted from `env.ClusterClient`).

> Transitive dependency note: `rgw/admin` pulls in `aws-sdk-go-v2` (request signing) as an
> indirect dependency. It is a consequence of this client choice, not a direct project dependency.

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

Cross-resource pre-flight (`Validate`): duplicate account `id`/`email`, account↔user `tenant` and
`service_id` consistency, and `max_users` capacity are all checked before any worker detaches.
A user referencing an `account_id` **not** declared in the manifest is allowed at validate time
(the account may pre-exist) and verified live during `Apply`.

## Reconciliation & Idempotency

Provisioning is **create-if-absent** (v1). Existing cluster objects are never modified or deleted
from the manifest; in-place updates are **Planned / Future**
(see [../01-philosophy-and-scope.md](../01-philosophy-and-scope.md)).

- **Order:** accounts → account users → standalone users, per endpoint. A reconciled account is
  cached (`accountVerifier`) so a dependent user's create-time check reuses it without a redundant
  `GetAccount`.
- **Create-if-absent:** `GetAccount`/`GetUser` first. On not-found, create with the declared fields
  and count it as `created`. If it already exists, leave it untouched, count it as
  `already exists`, and continue — so a re-run makes zero mutating calls. The provider holds no
  `Modify*`/`AddUserCap` methods.
- **Pre-create check only:** before creating a new `RGWAccountUser`, the target account's existence
  and tenant are verified (an absent or tenant-mismatched account is a hard error). When the user
  already exists, nothing is checked or changed.
- **Not-found classification:** a missing account surfaces as `NoSuchKey` on current Ceph; the
  provider treats the `admin.ErrNoSuchKey` sentinel (plus text fallbacks) as "create it".
- **Key semantics:** `generate_key` defaults to `true` on **create** only; keys of existing users
  are never rotated (there is no modify path).
- **Summary:** a concise combined stage summary omits zero-count types, e.g.
  `reconciled 1 RGW account (1 created), 2 RGW account users (1 created, 1 already exists)`.

## Testing Strategy

All tests are offline and `-race` clean, using in-package fakes for `rgwAdminClient`,
`clusterCommander`, `CommandRunner`, and a recording `ui.Reporter`. Coverage spans: standalone and
cross-resource validation; `cephdecl-admin` bootstrap (reuse / create / cap-upgrade / fallback) with
assertions that keys never appear in output or errors; endpoint & TLS discovery (filter, missing
daemon, CA configuration, IPv6); and reconciliation (create, existing-left-untouched even when
declared fields differ, missing/tenant-mismatched account errors on create, and ordering with the
account declared after its users). No test touches a live cluster.
