# 02 — Execution Model

`cephdecl apply` runs in two phases: a fast synchronous **pre-flight** in the caller's process,
then a **detached worker** that executes the pipeline. `cephdecl status` reads the worker's
file-backed state. Entry dispatch is in `cmd/cephdecl/main.go` (`apply`, `status`, `version`, and
the hidden `__worker`).

## Phase 1 — Foreground pre-flight (`cmd/cephdecl/apply.go`)

Runs inline so a bad manifest fails immediately with a non-zero exit, before anything detaches:

1. Resolve the manifest path to absolute and `manifest.LoadManifest` it.
2. Require a resolvable cluster FSID (from a `ClusterSpec`); it keys all run state.
3. `resourceRegistry().Validate(...)` — reject unknown resource kinds and run provider-scoped
   validation (see [04](04-resource-provider-architecture.md)).
4. `runstate.EnsureRoot` (hard-fail if the state root is not writable — no silent fallback) and
   `EnsureRunDir`.
5. Acquire the per-FSID `flock` (`apply.lock`); a second concurrent apply for the same FSID is
   refused with an actionable message.
6. Truncate prior run output, write the initial `state.json`, and update the `latest` pointer.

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

1. **manifest** — load and validate the manifest.
2. **bootstrap** — idempotent `cephadm bootstrap` (see [03](03-manifest-and-validation.md) and
   `internal/bootstrap`); skipped work when a matching cluster already exists on the host.
3. **connect** — open the `librados` connection and verify the live FSID against the manifest.
4. **apply** — submit HostSpecs (batched) then ServiceSpecs. Marked **skipped** with a non-blank
   summary when no hosts/services are declared.
5. **readiness** — block until the cluster converges (below).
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
