# 06 — CLI UX & Observability

The CLI is the product surface. Output is designed so humans get clear progress and machines get a
stable payload, without the two mixing.

## Command surface & help

`cmd/cephdecl/main.go` dispatches `apply`, `plan`, `status`, `version` (`--version`), and the hidden
`__worker`. Help is two-level:

- **Root help** is a concise, hand-written usage summary (`printUsage`) covering the public
  commands and their common flags. `__worker` is deliberately omitted — it is an internal
  self-exec target, not a user command.
- **Per-subcommand help** comes from each command's `flag.FlagSet` (`flag.ContinueOnError`): the
  Go flag package prints the full flag list with descriptions on `-h`/invalid input. `apply`,
  `plan`, and `status` flags carry real usage strings for this reason; the worker's do not (it is
  never invoked by hand).

`plan` is a read-only, synchronous dry-run: it reuses `apply`'s exact manifest load, FSID
resolution, and provider validation, then delegates to `orchestrator.Plan` (no worker, no flock, no
`state.json`/`events.jsonl`, no cephadm, no cluster mutation) and prints a Day-0 (create) or Day-2
(diff against live state) preview. It takes `-f`, `--fsid`, `--config`/`--keyring`, `--json`, and
`--verbose`.

## stdout vs stderr vs exit codes

- **stdout is the machine interface.** `version`, `status` (default human table is also stdout),
  `status --json`, `status --services`, and `plan` (both the human preview and `plan --json`) write
  their payload to stdout. `status --json` and `plan --json` each emit a single machine-readable
  document — the intended integration point.
- **stderr is for humans and logs.** All progress, stage output, warnings, and the `apply` startup
  summary go to stderr via `internal/ui`. Internal packages never call `fmt.Print*` or touch
  `os.Stdout`/`os.Stderr`; they take a `ui.Reporter` (see [02](02-execution-model.md)).
- **Exit codes.** A failed `apply` prints `Error: …` to stderr and exits non-zero. `status --watch`
  exits `0` when the run succeeded and `1` when it failed, so it is usable in scripts and CI.

## Operator-facing clarity

- **Accurate, dynamic stage summaries.** Stage summaries report what actually happened (e.g.
  `"2 hosts and 1 service spec applied"`), not a fixed template. Durations self-report; there are
  no hardcoded `[1/5]` counters.
- **Non-blank skip reasons.** A stage that does no work is either omitted (the conditional
  `resources` stage) or marked `skipped` with a concise, non-empty summary (e.g. apply →
  "no additional hosts or service specs declared"). `status` iterates whatever stages a run
  recorded, so it stays correct for older runs.
- **Daemon-level service counts.** Readiness and the services view compare running daemons against
  the **host-capped** target (`running/target`), so counts reflect reality on small clusters, not a
  nominal placement number.
- **Terminal width handling.** Output width is resolved as: real stdout TTY size, else the
  `COLUMNS` env var (set by `watch`, which pipes stdout so `GetSize` fails), else a default. This
  keeps tables aligned under `watch` and in non-TTY contexts.
- **Throttled high-frequency output.** Progress lines redraw in place on an interactive TTY and,
  when non-interactive, emit on change plus a periodic heartbeat with a repeat count — so a
  multi-hour converge does not spam identical lines.

## Observability model

A background run is observable entirely through files `status` reads: `state.json` (current
snapshot), `events.jsonl` (structured feed, secret-scrubbed), `bootstrap.log` (raw cephadm,
`0600`), and `worker.stderr`. `status --logs [--tail N] [--follow]` streams the raw bootstrap log;
`status --events N` shows recent structured events; `--json` serializes the whole snapshot.
Everything emitted to the structured feed and state is scrubbed per [05](05-security-and-secrets.md).
