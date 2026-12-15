# 01 — Philosophy & Scope

`cephdecl` turns a declarative YAML manifest into a converged Ceph cluster: parse → idempotently
`cephadm bootstrap` → push batched orchestrator specs over native `librados` → block at a
readiness gate → optionally provision logical resources. It is a single-shot, additive CLI, not a
controller.

## Core Tenets

1. **CLI-first, not a daemon (v1).** `cephdecl` is invoked, does its work, and exits. `apply`
   detaches a background worker (see [02](02-execution-model.md)) so a run survives the caller
   disconnecting, but there is no long-lived listening service and no continuous reconcile loop.

2. **Git-versioned declarative manifests.** The unit of truth is a multi-document YAML manifest
   (a file or a directory of `.yaml`/`.yml`). It is meant to live in version control and be
   applied repeatedly; every operation is idempotent so re-applying a manifest is safe.

3. **Additive, never destructive.** `apply` creates and converges what the manifest declares. It
   never prunes hosts, services, users, or any cluster object that the manifest omits. Removal is
   an operator decision, not a side effect of apply.

4. **Immutable-OS friendly.** `cephdecl` targets `bootc` / RHEL Image Mode / ostree hosts. It
   never runs `dnf install` or assumes host RPMs: it detects `/run/ostree-booted` and auto-adds
   `--skip-prepare-host` to `cephadm bootstrap`. Its run-state directory is created via a
   `tmpfiles.d` entry (see `packaging/cephdecl.tmpfiles`), not a post-install `mkdir`.

5. **Standalone, offline-buildable packaging.** The project builds to a single CGO binary
   (`librados` is linked). `make dist` vendors dependencies into a staged tree and the RPM
   `%build` compiles strictly offline from that vendored tarball — no network at package-build
   time. See the `Makefile` and `packaging/cephdecl.spec`.

6. **A clear orchestration boundary.** Cluster/MON/MGR operations go through `ClusterClient` over
   `go-ceph/rados`. Subprocesses (`CommandRunner`) are reserved for `cephadm bootstrap` and CLI
   tools that have no API (with a `cephadm shell` fallback). See
   [04](04-resource-provider-architecture.md) and `internal/clients/`.

7. **Protocol-agnostic core.** `internal/manifest`, `internal/orchestrator`,
   `internal/preconditions`, and `internal/runstate` know nothing about RGW/CephFS/RBD/etc. They
   see generic documents (`ClusterSpec`, orchestrator specs, and opaque `RawResource`). All
   protocol knowledge lives behind `internal/resources.Provider`. There are **no**
   `if serviceType == "..."` branches in core packages.

8. **Secrets stay out of durable state.** Raw secret values are never written to `state.json`,
   `events.jsonl`, or the worker argv; see [05](05-security-and-secrets.md).

## Non-Goals (v1)

These are explicitly out of scope unless a design doc is added first.

- **No long-running root HTTP/API daemon.** No `serve` mode, no listening socket. (An API/server
  transport is **Planned / Future** and would require a new execution-model doc and a security
  boundary doc.)
- **No continuous/background reconciliation.** `apply` runs once; there is no drift controller.
- **No in-place updates of existing logical resources.** Provisioning is create-if-absent: a
  declared resource that already exists on the cluster is left untouched. Editing existing
  resources from the manifest (drift reconciliation) is **Planned / Future**.
- **No destructive pruning** of resources absent from the manifest. Deleting a resource by
  removing it from the manifest is **Planned / Future** and, like updates, is deferred to a later
  version.
- **No inline plaintext secrets as the preferred model.** The manifest schema currently has a few
  inline credential fields (e.g. a dashboard password under `bootstrap_options`), but the
  direction is host file paths over inline secrets; inline values are scrubbed from durable state
  and never placed on argv. Broader secret-reference support is **Planned / Future**.
- **No remote host transport from the CLI itself.** Multi-host fan-out is delegated to `cephadm`
  orchestration over SSH, which cephadm owns; `cephdecl` does not open its own SSH connections.
