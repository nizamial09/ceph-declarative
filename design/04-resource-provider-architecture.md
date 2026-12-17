# 04 — Resource Provider Architecture

Logical, protocol-specific provisioning (RGW users/accounts, and future CephFS/RBD/SMB/NVMe-oF)
lives behind the `internal/resources` boundary. This is distinct from OSD/storage-daemon
deployment, which the core pipeline applies as native cephadm specs. The goal: add a protocol by
writing one self-contained sub-package, never by branching a core package.

## The contract (`internal/resources/provider.go`)

A provider implements:

| Method | Responsibility |
| --- | --- |
| `Name() string` | Stable identifier used in logs/errors (e.g. `"rgw"`). |
| `Order() int` | Deterministic dispatch order across providers (lower first; ties broken by `Name`). |
| `Kinds() []string` | The manifest `kind:` values this provider claims. |
| `Validate(claimed, parsedManifest) error` | Pre-flight, cross-resource validation of its claimed documents. |
| `Apply(ctx, env, claimed) error` | Reconcile the claimed resources against the ready cluster. |
| `Plan(ctx, planEnv, claimed) ([]plan.Item, error)` | Read-only classification of the claimed resources for `cephdecl plan`. |

`Env` carries only interfaces — `clients.ClusterClient`, `clients.CommandRunner`, and
`ui.Reporter` — so a provider reaches the cluster and reports progress without touching run-state
files or the terminal directly.

## Read-only planning (`Plan` / `PlanEnv`)

`cephdecl plan` is a read-only preview (see [02](02-execution-model.md)). Every provider implements
`Plan`, so new protocols participate in `plan` uniformly without any change to core orchestrator
code. `Plan` must **honestly reflect what `Apply` would do** and must never create, modify, or
delete anything — and, like `Apply`, never leak key material into an `Item.Reason`, `Item.Details`,
or an error.

`PlanEnv` is the read-only counterpart to `Env`:

- `ClusterExists bool` — when false the provider projects every declared resource as a `create`
  **without issuing any cluster call** (Day-0 preview).
- `TargetFSID string` — the resolved target FSID (traceability only).
- `CephClient clients.ClusterClient` — the read-only cluster client; **nil whenever `ClusterExists`
  is false**, so a provider guards against that before touching it.
- `DeclaredServices []manifest.OrchestratorDocument` — a read-only view of the manifest's service
  specs, so a provider can tell whether its backing daemon is declared in the same manifest even
  when it is not yet running.

`Registry.Plan` dispatches to each claiming provider in `Order()`-then-`Name()` sequence and
concatenates their `plan.Item`s, so the overall plan lists resources in deterministic provider
order. Each provider returns items tagged `Stage: "resources"` with its own `Provider` name.

`plan.Item` carries an `Action` — `create` (`+`), `configure` (`~`), `noop` (`=`), or `unknown`
(`?`). `configure` denotes an *additive* change to an existing resource and exists for future
providers that reconcile existing objects; **v1 create-if-absent providers never emit it**, because
they leave existing objects untouched. A provider emits `unknown` when it cannot inspect live state
read-only without mutating the cluster (e.g. a prerequisite credential is not yet provisioned).

## Registry & composition root

`resources.Registry` dispatches resources to providers in `Order()`-then-`Name()` sequence and
rejects unknown kinds. Crucially, `resources.DefaultRegistry()` is **empty**: concrete providers
live in sub-packages that import the `resources` boundary, so wiring them into `internal/resources`
would create an import cycle (`resources → rgw → resources`). The real registry is assembled at the
command composition root, `cmd/cephdecl/resources.go` (`resourceRegistry()`), and nowhere else.
Both the pre-flight validation and the `resources` pipeline stage use it.

## Core stays protocol-agnostic

`internal/manifest`, `internal/orchestrator`, `internal/preconditions`, and `internal/runstate`
must not import any provider or branch on a protocol. They only ever see `ClusterSpec`, generic
orchestrator specs, and opaque `RawResource`. A provider that needs a cluster capability the
`ClusterClient` interface does not expose (e.g. a raw mgr command) defines a **narrow local
interface** in its own package and type-asserts `env.ClusterClient` to it, rather than widening the
shared interface. (The concrete `*clients.RADOSClusterClient` carries generic `MonCommandJSON` /
`MgrCommandJSON` passthroughs for exactly this.)

## Reconciliation invariants

- **Create-if-absent (v1).** Look up current state first (`Get*`); create the resource when it is
  absent; if it already exists, leave it untouched and continue cleanly. A provider does **not**
  update or delete existing cluster objects from the manifest in v1. A second apply of the same
  manifest must therefore make zero mutating calls (every resource already exists). In-place
  updates and deletions are **Planned / Future** (see
  [01-philosophy-and-scope.md](01-philosophy-and-scope.md)).
- **Never rotate keys.** Credentials are generated at creation only; reconciliation never
  regenerates or rewrites them.
- **Pre-create safety checks are allowed, mutations are not.** A provider may verify preconditions
  before *creating* a resource (e.g. that a referenced parent exists and its immutable attributes
  match), but it must not mutate an existing object to fix drift.
- **Explicit dependency ordering within a provider.** When kinds depend on each other, the provider
  reconciles them in a fixed order and caches intermediate lookups per endpoint, rather than
  relying on manifest document order.
- **Bounded concurrency / batching is the provider's job.** Any fan-out, batching, or retry for a
  protocol is owned by that provider (mirroring how `internal/orchestrator` batches HostSpecs for
  core deployment). Core does not do it on a provider's behalf.
- **Secret hygiene.** Providers never log, format into errors, or persist key material
  (see [05](05-security-and-secrets.md)).

## Testability contract

Every external effect sits behind a **small internal interface** defined in the provider package
(e.g. a trimmed admin-API client, a narrow cluster-command interface). Tests supply fakes and run
fully offline — table-driven, no live Ceph, and `-race` clean. A provider should have thorough unit
coverage of its validation, reconciliation (create / already-exists-left-untouched / error), and
credential/endpoint discovery paths without a cluster. See [providers/rgw.md](providers/rgw.md) for
the worked example and the template to copy for new providers.
