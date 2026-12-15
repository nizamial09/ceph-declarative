# 05 — Security & Secrets

Secret handling is a hard invariant, not a best-effort. The rules below are enforced across
`internal/bootstrap`, `internal/runstate`, `internal/resources/*`, and the command layer.

## Secrets never reach durable state

- **Not in `state.json`, `events.jsonl`, or error strings.** Lines recorded to the event feed and
  state summaries are scrubbed (password/secret/token) and stripped of ANSI/noise before they are
  written. Providers additionally redact access/secret-key patterns from any error they wrap.
- **Not on the worker argv.** The detached worker receives the manifest **by path**, never by
  value, so a manifest that carries a credential never appears in `ps` output or process args.
- **Raw logs are locked down, not scrubbed.** `bootstrap.log` keeps `cephadm`'s raw output at
  `0600` (it may contain generated credentials); the scrubbed, structured view is what `status`
  surfaces. Run directories are `0700`, files `0600`.

## Prefer file paths over inline secrets

The guiding principle is to reference secrets by host file path rather than embedding them inline.
The manifest schema currently retains a few inline credential fields (e.g. an initial dashboard
password and registry auth under `bootstrap_options`); where present these are passed to `cephadm`
and then subject to the scrubbing/`0600` rules above. Broader secret-reference support (file/URI
references for all credentials) is **Planned / Future**.

## In-memory service-account bootstrap

Providers that need privileged protocol access do **not** ask the operator for keys. They
provision a dedicated service account on demand and hold its credentials only in memory for the
lifetime of a single `Apply`. The RGW provider's `cephdecl-admin` is the reference implementation:
it is created (idempotently) with exactly the capabilities it needs, its caps are upgraded in place
on existing clusters, and its access/secret keys are parsed into memory and never logged, returned
in errors, or written to state. See [providers/rgw.md](providers/rgw.md).

## TLS: verify, don't skip

When a provider talks to a TLS endpoint, it configures trust rather than disabling verification. The
RGW provider discovers the cluster root CA via `ceph orch cert-store get cert cephadm_root_ca_cert`
and installs it into the HTTP client's root pool, with explicit request timeouts. Certificate
verification is never turned off; if the CA cannot be fetched it falls back to the system trust
store, not to `InsecureSkipVerify`.

## Root execution & cluster safety

- `cephdecl` runs as root (it drives `cephadm` and reads `/var/lib/ceph`), so it follows the
  principle of least surprise: it never installs host packages, never runs destructive cluster
  commands, and refuses to act on a host already running a **different** cluster FSID.
- FSID guards are enforced at three layers (manifest, local monitor state, live `librados`) so a
  misdirected manifest cannot mutate the wrong cluster.

## Planned / Future

- A network/API transport would introduce a new authn/authz and transport-security boundary; it
  must be designed in a dedicated doc before any listening surface is added (see
  [01](01-philosophy-and-scope.md) non-goals).
- First-class secret references (paths/URIs) across all manifest credential fields.
