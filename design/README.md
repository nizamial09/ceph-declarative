# cephdecl Architecture & Design

These documents capture the *why* behind `cephdecl` — the architectural philosophies,
invariants, and boundaries that every change must respect. They complement (not duplicate) the
code: read the relevant doc before proposing or writing a change in that area. `AGENTS.md` is the
mandatory ruleset and points here; this directory is the reasoning behind those rules.

Each file is scoped to one concern and is meant to be read in 2–3 minutes. Statements describe
the codebase **as implemented today** unless explicitly marked **Planned / Future**.

## Index

| Doc | Read it when you are… |
| --- | --- |
| [01-philosophy-and-scope.md](01-philosophy-and-scope.md) | Touching anything; deciding whether a feature is in scope for v1. |
| [02-execution-model.md](02-execution-model.md) | Changing `apply`/`status`, the worker, the pipeline stages, locking, or run state. |
| [03-manifest-and-validation.md](03-manifest-and-validation.md) | Changing the manifest schema, parsing, or pre-flight validation. |
| [04-resource-provider-architecture.md](04-resource-provider-architecture.md) | Adding or changing a provider under `internal/resources/`. |
| [05-security-and-secrets.md](05-security-and-secrets.md) | Handling credentials, TLS, secret material, or root-level effects. |
| [06-cli-ux-and-observability.md](06-cli-ux-and-observability.md) | Changing CLI output, help text, exit codes, or `--json`. |
| [providers/rgw.md](providers/rgw.md) | Working on the RGW provider, or writing a new provider (use it as the template). |

## When to Add or Update a Design Doc

Keep this directory lean. It documents **core architecture**, not every change.

**Do** create or update a doc when you:
- Add a new resource provider under `internal/resources/<provider>/` → create
  `design/providers/<provider>.md` from the [RGW template](providers/rgw.md) and add a row to
  the index above.
- Introduce a new pipeline stage, execution/transport model (e.g. remote SSH transport, an API
  server mode), manifest composition / FSID-targeting model, or a security/credential boundary.
- Change an established invariant recorded in one of these files (update the doc in the same
  change, and flag it).

**Do not** create or churn docs for: bug fixes, minor CLI flag additions, test-only changes,
refactors that preserve behavior, or dependency bumps.

## Style Rules (enforced)

- No Mermaid diagrams. No ASCII box-art.
- Express architecture with prose, Markdown tables, numbered sequences, and short YAML/code
  snippets grounded in real package paths.
- Write for engineers: concrete, scannable, no fluff, no restating Go boilerplate.
