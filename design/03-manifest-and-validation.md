# 03 — Manifest & Validation

The manifest is one or more YAML documents (`---`-separated). Inputs are supplied with a
**repeatable** `-f` that accepts both files and directories (`-f cluster.yaml -f rgw/`). Each file is
read directly; each directory is walked recursively in lexical order (`filepath.WalkDir`), collecting
`.yaml`/`.yml` files (case-insensitive) while skipping hidden files, hidden directories, and
non-YAML files (so a `README.md` beside the manifests is ignored). Resolved paths are deduplicated
(by absolute path) with first-seen order preserved, and all documents across all inputs merge into a
single `ParsedManifest`. An empty directory is an error. Parsing lives in `internal/manifest/`; it
stays strictly protocol-agnostic.

Every parsed item (`ClusterSpec`, `ClusterRef`, `HostSpec`, `ServiceSpec`, `RawResource`) records the
`SourceFile` it came from. When more than one file (or any directory) is loaded, validation errors
name the file alongside the 1-based document position (e.g. `rgw/buckets.yaml (document 2): ...`).

## Document kinds

Each document is routed by a lightweight header (`internal/manifest/parser.go`) into exactly one
bucket. A document is either a declarative `kind:` **or** a native cephadm `service_type:`, never
both.

| Document | Identified by | Parsed into |
| --- | --- | --- |
| Cluster definition | `kind: ClusterSpec` | `ClusterSpec` (typed) — at most one across all files; `spec.fsid` required. |
| Cluster reference | `kind: ClusterRef` | FSID-only pin (strict decode, `spec.fsid` a valid UUID) for Day-2 manifests that target an existing cluster without a `ClusterSpec`. |
| Host spec | `service_type: host` | `OrchestratorDocument` → `HostSpecs`. |
| Service spec | `service_type: <other>` | `OrchestratorDocument` → `ServiceSpecs`. |
| Logical resource | any other `kind:` | `RawResource{Kind, DocIndex, RawYAML}` → `Resources`. |

The core parser does **not** interpret `RawResource` bodies. It preserves the kind, the 1-based
document index, and the raw YAML bytes; a registered `resources.Provider` claims and decodes them
later (see [04](04-resource-provider-architecture.md)). Adding a protocol never edits the parser.

Native cephadm specs (`service_type`) are passed through generically: the parser never
special-cases a service type. Bootstrap-level flags are similarly generic — see `bootstrap_options`
passthrough and `reservedBootstrapFlags` in `internal/bootstrap` (flags that have dedicated
`ClusterSpec` fields are rejected rather than duplicated).

## FSID is the spine

A single normalized (lowercased) FSID must hold across all documents; conflicting FSIDs are a parse
error that names both sources. The FSID may come from a `ClusterSpec`, one or more `ClusterRef`
documents (which must all agree), or the `--fsid` flag. The FSID keys the run-state directory and
lock, and is re-verified against the live `librados` connection (`VerifyLiveClusterFSID`).
`ParsedManifest.ExpectedHosts()` returns the deduplicated set of hostnames (bootstrap host + every
HostSpec, first-seen order) that the readiness gate waits on.

### Resolving the target FSID (`cephdecl apply`)

Pre-flight collects every explicit FSID — `--fsid`, `ClusterSpec.spec.fsid`, and each
`ClusterRef.spec.fsid` — and requires them to agree (case-insensitive); a disagreement fails fast
naming the conflicting sources. When no FSID is given explicitly and there is **no** `ClusterSpec`
(a Day-2 / resource-only apply), the target is auto-detected from local cluster discovery
(`bootstrap.DiscoverLocalClusterFSIDs`, which scans the Ceph data dir for a monitor): exactly one
local cluster is selected automatically; zero fails with "include a `ClusterSpec` to bootstrap, or
pass `--fsid`/`ClusterRef` to target an existing cluster"; two or more fails asking the operator to
disambiguate with `--fsid` or a `ClusterRef`.

## Validation philosophy

- **Strict decoding.** Provider specs are decoded with `yaml` `KnownFields(true)` so an unknown or
  misspelled field fails fast in pre-flight instead of being silently ignored.
- **1-based `DocIndex` in every error.** Validation errors name the offending document position so
  an operator can find it in a multi-document file.
- **Fail fast, foreground, before detaching.** All manifest and provider validation runs in the
  synchronous pre-flight ([02](02-execution-model.md)). A manifest that cannot succeed should never
  reach a detached worker.
- **Reject unknown resource kinds.** `Registry.Validate` rejects any `kind:` that no registered
  provider claims, referencing the exact document.
- **Cross-resource checks belong in the provider.** When one declared resource constrains another
  (e.g. an account user's tenant must match its account), the provider validates the relationship
  across all of its claimed documents during pre-flight. References to objects **not** declared in
  the manifest (e.g. a pre-existing cluster account) are allowed at validate time and verified live
  during `Apply`.

## Planned / Future

- **Overlays / merging semantics** beyond additive composition — e.g. a later file patching or
  overriding fields of an earlier document — are **Planned / Future**. Today multi-file composition
  is purely additive: documents from all `-f` inputs are concatenated, and the only cross-file rules
  are the single-`ClusterSpec` and single-FSID invariants.
- **Deletion / pruning** of resources removed from the manifest remains **Planned / Future** (apply
  is additive and create-if-absent; see [01](01-philosophy-and-scope.md)).
