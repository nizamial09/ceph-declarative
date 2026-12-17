# cephdecl end-to-end suite

This suite drives a **real, throwaway** Linux VM through the compiled `cephdecl` binary over SSH,
exercising cephadm bootstrap, CGO librados, RGW provisioning, external-cluster discovery, and the
`examples/terraform/` wrapper. It is gated behind the `e2e` build tag, so it never runs during a
normal `go test ./...`, and it adds no dependencies to `go.mod`/`vendor/` (standard library only).

**This suite is destructive.** It bootstraps and tears down a Ceph cluster on the target host. It
refuses to run unless you explicitly opt in with `E2E_ALLOW_DESTRUCTIVE=1`. Only ever point it at a
disposable VM you are willing to wipe.

## VM prerequisites

- A RHEL / CentOS Stream / Fedora VM (cephadm's supported base) reachable over SSH.
- `cephadm` and `podman` (or `docker`) installed and working.
- At least one spare, unused block device for OSDs (the suite uses an all-available-devices drive
  group). `all_available_devices` consumes empty disks on the host.
- Passwordless SSH as `root` (or a passwordless-`sudo` user) using a key file. The suite uses
  `ssh -o BatchMode=yes` and never prompts.
- Outbound network access to pull the Ceph container image.

## Environment variables

Required:

- `E2E_HOST` — IP/hostname of the throwaway VM. Empty ⇒ the suite skips with a usage message.
- `E2E_ALLOW_DESTRUCTIVE=1` — safety confirmation that the host is disposable. Unset ⇒ skipped.

Optional (defaults shown):

- `E2E_SSH_USER` (`root`), `E2E_SSH_KEY` (`~/.ssh/id_rsa`), `E2E_SSH_PORT` (`22`).
- `E2E_RPM` — local path to a cephdecl RPM to copy to the VM and install. **Preferred**, because the
  RPM's `dnf install` resolves the `librados2` runtime dependency the binary is linked against. When
  unset, the suite auto-discovers the newest RPM under `dist/rpmbuild/RPMS/` (built by `make rpm`).
- `E2E_BINARY` (`../../bin/cephdecl`) — fallback only, used when no RPM is found. A bare binary upload
  requires `librados2` to already be installed on the VM.
- `E2E_MON_IP` (defaults to `E2E_HOST`) — the mon IP written into the `ClusterSpec`.
- `E2E_IMAGE` — optional container image override for the `ClusterSpec`.
- `E2E_SECOND_HOST` — optional second node IP/hostname (reserved for multi-host runs).
- `E2E_RUN_TERRAFORM=1` — enable the Terraform wrapper subtest (skipped by default, and skipped if
  `terraform` is not installed).
- `E2E_KEEP_CLUSTER=1` — skip post-test teardown so you can inspect the cluster for debugging.

## Running

Build the RPM first (so the suite installs it and its `librados2` dependency on the VM), then invoke
the suite:

```sh
make rpm
E2E_HOST=192.168.122.50 \
E2E_ALLOW_DESTRUCTIVE=1 \
E2E_SSH_USER=root \
E2E_SSH_KEY=~/.ssh/id_ed25519 \
make test-e2e
```

The suite auto-discovers the RPM under `dist/rpmbuild/RPMS/`; pass `E2E_RPM=<path>` to pick a
specific one. Equivalently, without the Makefile:

```sh
E2E_HOST=192.168.122.50 E2E_ALLOW_DESTRUCTIVE=1 \
  go test -tags=e2e -v -count=1 -timeout=20m ./test/e2e/...
```

If you cannot build an RPM, run `make build` and ensure `librados2` (or `ceph-common`) is installed
on the VM; the suite then falls back to uploading `bin/cephdecl` directly.

To include the Terraform wrapper subtest, add `E2E_RUN_TERRAFORM=1` and ensure `terraform` is on
`PATH`.

## What it does (ordered subtests)

1. `01_InstallAndPreFlight` — install cephdecl (RPM preferred, binary fallback), verify
   `cephdecl version`, assert strict-decode
   rejection of an unknown `ClusterSpec` field, and run a Day-0 `plan --json` (asserting
   `cluster_exists=false`, `summary.create>0`, and that `/var/lib/cephdecl` is never written).
2. `02_BootstrapFailureSecretRedaction` — force a bootstrap failure with a sentinel dashboard
   password and assert the secret never reaches `state.json`, `events.jsonl`, or `status --json`,
   and that `/var/lib/cephdecl` is mode `0700`.
3. `03_Day0BootstrapAndRGW` — bootstrap a single-node cluster with OSDs, RGW, an account, users, and
   a bucket; verify success and independently confirm the cluster FSID and bucket via `cephadm shell`.
4. `04_IdempotentPlanAndDay2Additive` — re-plan the same manifest (pure no-op) and apply a Day-2-only
   manifest adding one bucket, verifying both buckets exist.
5. `05_ExternalClusterDiscovery` — move `/var/lib/cephdecl` aside (restored afterwards) and confirm
   `status`/`plan` still discover the live cluster with zero side effects.
6. `06_TerraformWrapper` — (only with `E2E_RUN_TERRAFORM=1`) drive `examples/terraform/` through
   `init`/`apply`/`plan -detailed-exitcode`/`destroy`, asserting idempotency and that `destroy`
   leaves the cluster untouched.
