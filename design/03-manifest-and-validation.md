# 03 — Manifest & Validation

The manifest is one or more YAML documents (`---`-separated) in a single file, or every
`.yaml`/`.yml` file in a directory. Parsing lives in `internal/manifest/`; it stays strictly
protocol-agnostic.

## Document kinds

Each document is routed by a lightweight header (`internal/manifest/parser.go`) into exactly one
bucket. A document is either a declarative `kind:` **or** a native cephadm `service_type:`, never
both.

| Document | Identified by | Parsed into |
| --- | --- | --- |
| Cluster definition | `kind: ClusterSpec` | `ClusterSpec` (typed) — exactly one allowed; `spec.fsid` required. |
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

A single FSID must hold across all documents (`registerAndValidateFSID`); conflicting FSIDs are a
parse error. The FSID keys the run-state directory and lock, and is re-verified three ways:
the parsed manifest, the local monitor state during bootstrap, and the live `librados` connection
(`VerifyLiveClusterFSID`). `ParsedManifest.ExpectedHosts()` returns the deduplicated set of
hostnames (bootstrap host + every HostSpec, first-seen order) that the readiness gate waits on.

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

- **Richer multi-file composition** (ordering/overlays across many files beyond "apply every file
  in a directory") is **Planned / Future**.
- **Apply-time `--fsid` targeting.** Today `apply` derives the FSID from the manifest, while
  `status` accepts `--fsid`/`--manifest`. An explicit apply-time FSID-targeting model is
  **Planned / Future**.
