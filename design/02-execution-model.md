# 02 — Execution Model

`cephdecl apply` runs in two phases: a fast synchronous **pre-flight** in the caller's process,
then a **detached worker** that executes the pipeline. `cephdecl status` reads the worker's
file-backed state. `cephdecl plan` is a separate, fully synchronous, read-only preview (below).
Entry dispatch is in `cmd/cephdecl/main.go` (`apply`, `plan`, `status`, `version`, and the hidden
`__worker`).

## Phase 1 — Foreground pre-flight (`cmd/cephdecl/apply.go`)

Runs inline so a bad manifest fails immediately with a non-zero exit, before anything detaches:

1. Resolve every repeatable `-f` input (file or directory) to an absolute, deduplicated path set and
   `manifest.LoadManifests` them into one merged manifest.
2. Reject an empty manifest (no `ClusterSpec`, `HostSpec`, `ServiceSpec`, or logical resource).
3. Resolve the target FSID from `--fsid` / `ClusterSpec` / `ClusterRef` (with conflict checks), or —
   for a Day-2 apply with no explicit FSID — local cluster discovery
   (see [03](03-manifest-and-validation.md)). The FSID keys all run state.
4. `resourceRegistry().Validate(...)` — reject unknown resource kinds and run provider-scoped
   validation (see [04](04-resource-provider-architecture.md)).
5. `runstate.EnsureRoot` (hard-fail if the state root is not writable — no silent fallback) and
   `EnsureRunDir`.
6. Acquire the per-FSID `flock` (`apply.lock`); a second concurrent apply for the same FSID is
   refused with an actionable message.
7. Truncate prior run output, write the initial `state.json`, and update the `latest` pointer.

The resolved absolute paths and `--fsid` are forwarded to the detached worker, so background
execution loads the exact same manifest set and targets the same cluster regardless of the worker's
working directory.

## Phase 2 — Execution

- **`--foreground`:** run `runPipeline` inline against a terminal `ui.Reporter`; the recorder
  mirrors progress to both the terminal and the run-state files.
- **Default (background):** `spawnWorker` self-execs the binary as `__worker` in a new session
  (`SysProcAttr{Setsid: true}`), with stdin/stdout to `/dev/null` and stderr to
  `<run-dir>/worker.stderr`. The held lock's open file description is passed to the child via
  `ExtraFiles` (lands at fd 3). The parent then closes its own copy of the lock **without
  unlocking**, so ownership transfers to the worker with no release/re-acquire race. The parent
  prints a startup summary and returns.

The worker (`cmd/cephdecl/worker.go`) adopts the inherited lock fd, reloads `state.json`, records
its PID, renders to `ui.Discard()` (nothing watches its terminal), and runs the same
`runPipeline`. All operator visibility comes from the state/event files `status` reads. Because it
is `Setsid`-detached, it survives the caller's shell closing or SSH dropping.

## `cephdecl plan` — read-only preview (`cmd/cephdecl/plan.go`, `internal/orchestrator/plan.go`)

`plan` is a synchronous dry run that reports what an `apply` of the same manifest would do, with
**zero side effects**: it never spawns `__worker`, never acquires the `apply.lock`, never writes
`state.json` / `events.jsonl` / `bootstrap.log`, never runs `cephadm`, and never mutates the
cluster. It is a hard invariant — a `plan` that changes anything is a bug.

The command layer reuses `apply`'s exact pre-flight (`resolveManifestPaths` →
`manifest.LoadManifests` → `resolveTargetFSID` → `resourceRegistry().Validate`), so validation
logic is not duplicated, then calls `orchestrator.Plan(ctx, PlanOptions)` and prints the resulting
`plan.Result` to **stdout** — human-readable by default, or `--json` for machines. Validation and
connection errors go to stderr (via `main`), exit non-zero; success exits `0`. `plan` takes the
same repeatable `-f` / `--file` and `--fsid` as `apply`, plus `--json` and `-v` / `--verbose`.

`orchestrator.Plan` decides Day-0 vs Day-2 from a read-only, CGO-free local-cluster discovery
(injected `DiscoverLocalFSIDs`, a filesystem scan — not a cluster call):

- **No local cluster, `ClusterSpec` present (Day-0):** project the `ClusterSpec` as `create`, every
  `HostSpec`/`ServiceSpec` as `create` ("cluster not yet bootstrapped"), and invoke each provider's
  `Plan` with `ClusterExists: false`. No cluster connection is opened.
- **No local cluster, no `ClusterSpec`:** fail fast (`ErrNoClusterForDay2`), mirroring `apply`'s
  Day-2 "nothing to target" error.
- **Local cluster exists (Day-2):** connect read-only (injected `Connect`), verify the live FSID
  against the resolved target (fail fast on mismatch), mark `ClusterSpec` as `noop`, classify each
  `HostSpec` (`orch host ls`) and `ServiceSpec` (`orch ls`) as `create`/`noop` against live state,
  and invoke each provider's `Plan` with `ClusterExists: true` and the live client.

The model lives in the dependency-free leaf package `internal/plan`: an `Action`
(`create` `+` / `configure` `~` / `noop` `=` / `unknown` `?`), an `Item` (stage, provider, kind,
name, action, reason, optional source/doc traceability and non-secret detail notes), a `Summary`
(per-action counts), a `Breakdown` of `KindSummary` entries (per-(stage, provider, kind) counts in
canonical-stage-then-first-seen order, so execution order is preserved, not alphabetized), and a
`Result` tying them together (target FSID, cluster-exists flag, items, summary, breakdown).

The text renderer (`FormatText(result, FormatOptions)`) is designed to stay readable from tiny
manifests up to clusters with hundreds of hosts and thousands of users/buckets. It always prints a
header (cluster + Day-0/existing mode) and the high-level count table. By **default** (compact) it
then prints a `Changes:` section of only the actionable items (create/configure/unknown), grouped by
`(stage, action, kind)`, previewing up to `FormatOptions.PreviewLimit` (default 5) names per group
and collapsing the rest into `... (+N more)`; `noop` items are reflected only in the table, and
boilerplate reasons are never repeated per line. With `FormatOptions.Verbose` it lists every item
with markers and indented details instead. The footer is the one-line summary, a `--verbose` hint
when compact output folded detail away, and the "No changes were made." read-only guarantee. The
`--json` serializer emits the full `Result` (items, summary, breakdown). Secret hygiene is identical
to `apply`: no key material appears in any item, detail, or error.

## Local cluster discovery (`internal/discovery/`)

`cephdecl` works the same whether a cluster was bootstrapped by `cephdecl apply` or externally
(`cephadm bootstrap`, `cephadm-ansible`, etc.). A single read-only, CGO-free package,
`internal/discovery`, is the one place that finds local clusters by **filesystem inspection only** —
it never shells out to `cephadm` or opens a RADOS connection. All three commands share it, so a
cluster cephdecl has never touched is recognised with no new flags, toggles, or `--json` fields.

`Discover(Options)` merges three sources into a deduplicated, FSID-sorted `[]DiscoveredCluster`
(`FSID`, `HasRunState`, resolved `ConfigPath`, `KeyringPath`); roots are injectable for offline tests:

- **cephdecl run state** — `<state-dir>/runs/<uuid>/state.json` (UUID-validated); sets `HasRunState`.
- **cephadm data dir** — UUID-named directories under `/var/lib/ceph/<uuid>` that carry cluster
  content (a daemon subdirectory or a `config`/`keyring` file). Non-UUID siblings (`crash`, `tmp`,
  `bootstrap-osd`, …) and empty leftover UUID dirs are ignored.
- **cluster config** — the `fsid` declared in `/etc/ceph/ceph.conf` (`[global]` or top-level only;
  `#`/`;` comments and other sections are skipped).

`ResolveConnection(fsid, Options)` picks the config/keyring for `librados`: it uses
`/etc/ceph/ceph.conf` when that file's FSID matches the target (or declares none, so there is no
conflict), otherwise falls back to `/var/lib/ceph/<fsid>/config` (and the sibling `keyring`). The
live FSID is still verified against the target before any specs are applied — discovery only locates
candidates; it never relaxes the identity guard.

Wiring, with no behavioural or schema change to the commands:

- **`apply` / `plan`** resolve a Day-2 target FSID from discovery when none is given (a single local
  cluster is selected; 2+ fail fast asking for `--fsid`), and resolve connection paths via
  `ResolveConnection` unless `--config` / `--keyring` were set explicitly.
- **`status`** with no `--fsid` selects the one discovered cluster (2+ → the same disambiguation
  error). For an externally bootstrapped cluster with no `state.json` yet, it **synthesizes an
  in-memory snapshot** (writing nothing): bootstrap is marked skipped ("cluster already exists
  (externally bootstrapped)"), the remaining stages skipped ("no cephdecl apply has run on this
  cluster"), and overall status reflects a live reachability probe (succeeded when the cluster
  answers and its FSID matches, failed otherwise). The state/stage/`--json` schema is identical to a
  real run, and once `cephdecl apply` has run on the cluster its persisted `state.json` takes
  precedence over synthesis.

`internal/bootstrap` reuses the same package (`discovery.CephDataDirFSIDs`) for its idempotent
"is this cluster already here?" check, so there is a single discovery implementation.

## Concurrency & persistence (`internal/runstate/`)

`runstate` is deliberately CGO-free (no `go-ceph`) so it is fast and trivially unit-testable.

| Artifact | Path (under `/var/lib/cephdecl/runs/<fsid>/`) | Purpose |
| --- | --- | --- |
| `apply.lock` | `apply.lock` | Per-FSID `flock`; held for the worker's life, also detects crashed workers. |
| `state.json` | `state.json` | Current run snapshot; written atomically (temp + `fsync` + rename). |
| `events.jsonl` | `events.jsonl` | Append-only structured event feed (secret-scrubbed). |
| `bootstrap.log` | `bootstrap.log` | Raw `cephadm` output, `0600`. |
| `worker.stderr` | `worker.stderr` | Detached worker's stderr (captures CGO aborts / panics). |

The run dir is `0700`, files `0600`. A `latest` pointer at the state root lets `status` default to
the most recent FSID. `runstate.Recorder` decorates a `ui.Reporter`, so `bootstrap`,
`orchestrator`, and `preconditions` report progress without knowing state files exist.

## Pipeline stages (`cmd/cephdecl/pipeline.go`)

Baseline is five stages; a sixth is appended only when the manifest declares logical resources.

1. **manifest** — load and validate the merged manifest.
2. **bootstrap** — idempotent `cephadm bootstrap` (see [03](03-manifest-and-validation.md) and
   `internal/bootstrap`); skipped work when a matching cluster already exists on the host. On a Day-2
   apply (**no `ClusterSpec`**) the stage is marked **skipped** with a non-blank summary
   ("no ClusterSpec in manifest; targeting existing cluster") and no bootstrap preconditions are
   required — the target cluster's identity is instead verified live in the connect stage.
3. **connect** — open the `librados` connection and verify the live FSID against the resolved target
   FSID (the sole cluster-identity guard on a Day-2 apply), failing fast on mismatch.
4. **apply** — submit HostSpecs (batched) then ServiceSpecs. Marked **skipped** with a non-blank
   summary when no hosts/services are declared (including a resource-only Day-2 apply).
5. **readiness** — block until the cluster converges (below). With no hosts/services declared it
   reduces to a connectivity/health check and returns as soon as the cluster is reachable.
6. **resources** *(conditional)* — provision logical resources via the provider registry; present
   only when resources are declared, so plain cluster/host/daemon deployments end at readiness.

`status` iterates whatever stages a `state.json` contains, so it stays compatible with older runs.

### Host batching

`--host-batch-size` (default 25) bounds how many HostSpecs are submitted per `orch apply` call.
HostSpecs go in before ServiceSpecs, and transient mgr errors are retried with bounded backoff.
This keeps a single apply over hundreds of hosts from overwhelming the mgr (exercised at 500 hosts
in `internal/orchestrator/scale_test.go`).

### Readiness / convergence (`internal/preconditions/gate.go`)

The gate waits (bounded by `--timeout`, default 15m) for: every expected host online; managed
services in `orch ls` at their **host-capped** target count; declared services deployed; and OSDs
up+in via `osdmap` with no blocking PGs. OSDs are verified via `osdmap` rather than polling
unfiltered `orch ps`. A single-node bootstrap (no HostSpecs) still converges — expected hosts
reduces to the one bootstrap host. Progress output is throttled (on change plus a heartbeat).
