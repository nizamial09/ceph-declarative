# AGENTS.md

## Project Scope
- `cephdecl` is a standalone Go CLI for declarative Day-0→Day-2 Ceph deployment: parse YAML
  manifests, idempotently `cephadm bootstrap`, push batched orchestrator specs over native RADOS,
  then block at a readiness gate until the cluster converges. Entrypoint: `cmd/cephdecl`.
- `apply` runs **background-by-default** (detached worker) with file-backed run state; `cephdecl
  status` reports on it. `--foreground` runs inline. Scale target: single-shot apply over hundreds
  of hosts (batched HostSpec apply is exercised at 500 hosts in `internal/orchestrator/scale_test.go`).
- Non-goals (do not add unless asked): continuous/background reconciliation, a long-lived `serve`
  daemon, and destructive pruning of resources omitted from the manifest. `apply` runs once; it is
  additive only.

## Design Docs — Mandatory Reading & Adherence
`design/` holds the architectural philosophies behind `cephdecl`. They are binding, not optional
background. Before proposing or writing code in an area, read the mapped doc(s) and follow them.
Keep this file as the ruleset/index; do not copy design docs into it.

| Change type / subsystem | Read first |
| --- | --- |
| Anything; scope questions | `design/01-philosophy-and-scope.md` |
| `apply`/`status`/worker, pipeline stages, locking, run state | `design/02-execution-model.md` |
| Manifest schema, parsing, validation | `design/03-manifest-and-validation.md` |
| Any `internal/resources/<provider>/` change | `design/04-resource-provider-architecture.md` + `design/providers/<provider>.md` |
| Credentials, TLS, secrets, root effects | `design/05-security-and-secrets.md` |
| CLI output, help, exit codes, `--json` | `design/06-cli-ux-and-observability.md` |

Non-negotiable invariants (each is detailed in a design doc — violating one requires flagging it
to the user first, not a silent workaround):
- Protocol-agnostic core: no provider imports or `if serviceType/kind == "..."` branches in
  `internal/manifest`, `internal/orchestrator`, `internal/preconditions`, `internal/runstate`.
- Strict manifest decoding (`KnownFields(true)`) with 1-based `DocIndex` in errors.
- Fail-fast foreground pre-flight validation before any worker detaches.
- Create-if-absent resource provisioning (v1): `Get*` first, create when absent, leave existing
  objects untouched; never rotate keys. New providers must NOT implement update/delete of existing
  resources unless the user explicitly asks — in-place updates and deletions are Planned / Future.
- Zero secret leakage into `state.json`, `events.jsonl`, logs, errors, or worker argv.
- Offline, cluster-free unit tests; run `-race` on concurrency-sensitive packages.
- Docs use prose/tables/snippets only — no Mermaid, no ASCII box-art.

If a requested change conflicts with an established design philosophy, say so and propose the
design-doc update before implementing it.

### When to create/update a `design/` doc
DO (core architecture only):
- New provider under `internal/resources/<provider>/` → add `design/providers/<provider>.md` from
  the `design/providers/rgw.md` template and register it in `design/README.md`.
- New pipeline stage, execution/transport model (e.g. remote SSH, API server mode), manifest
  composition / FSID-targeting model, or security/credential boundary.
- Changing an established invariant recorded in a `design/*.md` file (update the doc in the same
  change).

DO NOT create or churn `design/` docs for: bug fixes, minor CLI flag additions, test-only changes,
behavior-preserving refactors, or dependency bumps.

## Environment & Commands
CGO is mandatory for every `go` command — `go-ceph/rados` links `librados`.
- Prerequisites (Fedora/RHEL): `golang`, `gcc`, `librados-devel`.
- Build: `make build`  → `CGO_ENABLED=1 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/cephdecl ./cmd/cephdecl`
- All tests: `make test`  → `CGO_ENABLED=1 go test -v ./...`
- Single test: `CGO_ENABLED=1 go test -v ./internal/runstate -run TestLockContention`
- Race (concurrency-sensitive pkgs): `CGO_ENABLED=1 go test -race ./internal/runstate ./internal/ui`
- Vet: `CGO_ENABLED=1 go vet ./...` · Format: `gofmt -l .` (check) / `gofmt -w .` (apply)
- No lint target or linter config exists; use `gofmt` + `go vet`. `make clean` removes `bin/`.
- Run: `bin/cephdecl apply -f <manifest|dir> [--foreground] [--state-dir DIR] [--timeout 15m] [--log-format text|json]`
  then `bin/cephdecl status [--watch|-w] [--json] [--logs [--tail N] [--follow|-f]]`

## Repository Map
- `cmd/cephdecl/` — CLI: `main.go` (dispatch: apply/status/plan/version/hidden `__worker`), `apply.go`
  (preflight + detach), `flags.go` (shared flag parsing/target resolution), `worker.go`, `pipeline.go`
  (shared 5-stage pipeline), `resources.go` (application provider registry wiring), `plan.go`
  (read-only `plan` command), `status.go`, `render.go`.
- `internal/manifest/` — multi-document YAML loader, typed models, routing by `kind`/`service_type`, FSID validation.
- `internal/clients/` — `ClusterClient` (RADOS) and `CommandRunner` interfaces plus host implementations;
  `clients/clientstest` holds the embeddable `FakeClusterClient` shared by `*_test.go` fakes.
- `internal/cephstate/` — shared, stdlib-only, protocol-agnostic decoders + helpers for live Ceph state
  (`orch host ls`/`orch ls`/`ceph status`): host online/schedulable, service-target capping, blocking-PG count.
- `internal/bootstrap/` — idempotent `cephadm bootstrap`, OSTree detection, FSID guards.
- `internal/orchestrator/` — batched HostSpec/ServiceSpec submission with bounded retry; read-only `Plan`.
- `internal/preconditions/` — service-agnostic readiness gate (OSD/PG/service counts).
- `internal/discovery/` — unified read-only local-cluster discovery (data dir + run state) and connection resolution.
- `internal/plan/` — protocol-agnostic plan model (`Item`/`Result`) shared by the core and resource providers.
- `internal/ui/` — output boundary: `Reporter` over `log/slog` (text + json), the only package that writes to the terminal.
- `internal/runstate/` — file-backed run state (flock, atomic `state.json`, `events.jsonl`, raw `bootstrap.log`); CGO-free.
- `internal/resources/` — generic post-readiness logical-resource provisioning boundary: `Provider`
  interface + deterministic `Registry`. Protocol packages (RGW, CephFS, RBD, SMB, NVMe-oF) plug in as
  sub-packages; core stays agnostic. Distinct from OSD/storage-daemon deployment, which is native cephadm.
- `examples/` — sample manifest + terraform. `test/e2e/` — build-tag-gated (`//go:build e2e`) end-to-end
  suite driving a throwaway SSH VM through real cephadm/librados. `bin/` — build output.

## Architectural Invariants
- Generic passthrough, no per-service branches: the parser routes any `service_type` uniformly;
  `bootstrap_options` pass through generically; flags with dedicated `ClusterSpec` fields live in
  `reservedBootstrapFlags` and are rejected. Never add `if serviceType == "..."`.
- Storage-protocol agnostic core: `manifest`, `bootstrap`, `orchestrator`, `preconditions`, `runstate`,
  and the `apply`/`status` commands know nothing about RGW/CephFS/RBD/etc. Non-core declarative documents
  parse into generic `manifest.RawResource{Kind, DocIndex, RawYAML}` slices; the parser never interprets
  them. All protocol-specific provisioning lives behind `internal/resources.Provider`
  (`Name`/`Order`/`Kinds`/`Validate`/`Apply`), wired into `resources.DefaultRegistry()`. Pre-flight calls
  `Registry.Validate` to reject any `kind` no provider claims (referencing the offending document) and to
  run provider-scoped validation before detaching. The optional post-readiness `resources` stage calls
  `Registry.Apply` in deterministic `Order()`-then-`Name()` sequence. That stage is present (as stage 6,
  after `readiness`) only when the manifest declares resources; plain cluster/host/daemon deployments end
  at `readiness` with five stages and no `resources` row. Add a new protocol by writing a provider
  sub-package and registering it in `DefaultRegistry()` — never by branching in a core package.
- Stage table hygiene: a stage that will not run is either omitted (the optional `resources` stage when
  none are declared) or marked `skipped` with a concise, non-blank `Summary` (e.g. `apply` →
  "no hosts or services declared"). `status` iterates whatever stages a `state.json` contains, so it stays
  backward-compatible with older runs (five stages, a legacy `storage` stage, or the new `resources` stage).
- RADOS vs subprocess split: all MON/MGR ops go through `ClusterClient` over `go-ceph/rados`.
  `CommandRunner` subprocesses are reserved for `cephadm bootstrap` and CLI tools lacking an API.
- Output boundary: human/log output goes to **stderr** through `internal/ui`; **stdout is reserved**
  for machine payloads (`version`, future plan/export, `status --json`). `internal/*` packages never
  call `fmt.Print*`/`os.Stdout`/`os.Stderr` — they take a `ui.Reporter`. `internal/runstate.Recorder`
  decorates a `ui.Reporter`, so bootstrap/orchestrator/preconditions stay unaware of state files.
- Run state: one dir per FSID under `<state-dir>/runs/<fsid>/` (`0700` dir, `0600` files). `apply.lock`
  is an `flock` held for the worker's life (also detects crashed workers); `state.json` is written
  atomically (temp+fsync+rename); the lock OFD is inherited by the detached worker via fd 3 (no
  release/re-acquire race). Default state root `/var/lib/cephdecl` hard-fails if unwritable (no XDG fallback).
- Secrets: never persist raw secret values. `bootstrap.log` keeps cephadm output **raw at 0600**, but
  lines recorded to `events.jsonl` / `state.json` summaries are **scrubbed** (password/secret/token)
  and stripped of ANSI/noise. No secrets on the worker argv (the manifest is passed by path).
- Scale/batching: apply HostSpecs in batches (default 25) before ServiceSpecs; retry transient mgr
  errors. The readiness gate filters `orch ls` by type and verifies OSDs via `osdmap`, never polling
  unfiltered `orch ps`. High-frequency output is throttled (change + 30s heartbeat / in-place TTY redraw).
- OSTree/Image Mode: detect `/run/ostree-booted` and auto-add `--skip-prepare-host` unless already set.
  Never assume host RPMs or run `dnf install`.
- FSID guards: enforce one FSID across documents, refuse to act on a host running a different cluster,
  and verify the live RADOS FSID against the manifest before applying specs.

## Coding & Testing Conventions
- Descriptive, fully-spelled names (`parsedManifest`, `clusterClient`, `recorder`); no single letters.
  Prefer positive booleans (`workerAlive`, not `notDead`). Flat control flow with early returns.
- Wrap errors with context: `fmt.Errorf("...: %w", err)`. Never swallow an error silently.
- Keep external side effects behind interfaces (`clients.ClusterClient`, `clients.CommandRunner`,
  `ui.Reporter`); test with fakes/mocks (`scaleMockClusterClient`, `fakeCommandRunner`, `ui.Discard`).
  `internal/runstate` tests use `t.TempDir()` and never touch a real cluster. Add/update `*_test.go`
  for every behavior change, including error and FSID-mismatch paths.
- Secrets use `0600` files removed via `defer`; durations render as `*_ms` in JSON, human in text.

## Boundaries

### Always
- Run `make test` and `CGO_ENABLED=1 go vet ./...` before concluding; confirm `make build` succeeds
  after touching shared packages or interfaces. Race-test `internal/runstate`/`internal/ui` when changing them.
- Keep new external effects behind the `clients`/`ui` interfaces so tests stay cluster-free.
- Preserve idempotency, the FSID guards, the per-FSID lock, and secret scrubbing.

### Ask First
- Before adding a `go.mod` dependency or new CGO C-library binding (e.g. `librbd-devel`).
- Before changing the manifest schema, CLI flags, run-state layout, or state-dir default incompatibly.
- Before implementing a concrete `internal/resources/*` provider (RGW, CephFS, RBD, SMB, NVMe-oF) or adding
  protocol dependencies (e.g. RGW/S3 `aws-sdk-go-v2`). The generic `internal/resources` boundary itself is in place.

### Never
- Never run `cephadm bootstrap`, `ceph orch apply`, or any live-cluster command during development or tests.
- Never write secrets (keyrings, dashboard/registry passwords, S3 secrets) into `state.json`,
  `events.jsonl`, or the worker argv; never commit real keyrings, passwords, or live FSID configs.
- Never have `internal/*` packages print directly; never put human output on stdout.
- Never delete or skip existing tests to make the suite pass, and never add destructive/pruning cluster ops.
