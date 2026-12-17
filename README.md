# cephdecl

`cephdecl` is a standalone Go CLI for declarative Ceph deployment. It parses YAML
manifests, idempotently bootstraps a cluster with `cephadm`, pushes batched orchestrator
specs (hosts and services) over a native `librados` connection, and blocks at a readiness
gate until the cluster converges. `apply` runs a fast synchronous pre-flight (manifest
validation, FSID guards, lock acquisition) and then detaches a background worker by
default; `cephdecl status` reports on that run.

https://github.com/user-attachments/assets/f22dd35b-36a7-473f-be23-e56af38d0c22

## Prerequisites

Building links against `librados` through cgo, so `CGO_ENABLED=1` and the librados headers
are required.

Build host (Fedora/RHEL):

```sh
sudo dnf install -y golang gcc librados-devel rpm-build
```

- Go 1.26+ (per `go.mod`), `gcc`, and `librados-devel` to build.
- `rpm-build` only if you build RPMs (see below).

Runtime host (Fedora/RHEL):

```sh
sudo dnf install -y cephadm librados2
```

- `cephadm` on `PATH` (invoked for bootstrap).
- `librados2` (provides `librados.so.2`, linked at runtime).
- Run as `root`; the bootstrap host needs working SSH to every managed host (configure the
  SSH user/keys via `bootstrap_options` in the manifest).

## Build & Test

```sh
make build                            # -> bin/cephdecl
CGO_ENABLED=1 go test -race ./...     # full test suite
CGO_ENABLED=1 go vet ./...
gofmt -l .                            # formatting check (no output = clean)
```

The unit suite is offline and cluster-free. A separate, **destructive** end-to-end suite drives a
throwaway VM through real cephadm/librados/RGW/Terraform via `make test-e2e` (gated behind the `e2e`
build tag; requires `E2E_HOST` and `E2E_ALLOW_DESTRUCTIVE=1`). See
[`test/e2e/README.md`](test/e2e/README.md).

`make build` injects version metadata via `-ldflags` (derived from git when present,
otherwise `0.1.0`/`unknown`). Inspect it with `bin/cephdecl version`.

## Usage

A minimal manifest declares one `ClusterSpec` (with an `fsid`) and any number of native
cephadm `service_type` documents. Documents can live in one file or be split across many — `-f` is
repeatable and accepts both files and directories (directories are walked for `.yaml`/`.yml`,
skipping hidden and non-YAML files such as `README.md`):

```sh
cephdecl apply -f cluster.yaml               # single file
cephdecl apply -f examples/manifests/        # a directory of split files
cephdecl apply -f cluster.yaml -f rgw/       # mix files and directories
```

### Previewing changes (`cephdecl plan`)

`cephdecl plan` is a read-only dry run: it prints exactly what `cephdecl apply` would do without
changing anything, spawning a worker, or writing run state. It takes the same repeatable `-f` /
`--file` inputs and `--fsid` as `apply`, plus `--json` and `-v` / `--verbose`:

```sh
cephdecl plan -f cluster.yaml                 # compact human-readable preview to stdout
cephdecl plan -f cluster.yaml -v              # or --verbose: list every resource and its details
cephdecl plan -f examples/manifests/ --json   # machine-readable JSON for CI / scripting
cephdecl plan -f day2-rgw.yaml --fsid 588a44b8-db80-4573-820f-b2f4c4d0268a
```

The default output stays compact even for large clusters (hundreds of hosts, thousands of
users/buckets): a header, a high-level per-kind count table (`CREATE` / `CONFIGURE` / `UNCHANGED`,
plus `UNKNOWN` only when relevant), and a `Changes:` section that previews up to five resource names
per group and collapses the rest into `... (+N more)`. `-v` / `--verbose` lists every individual
resource with its details, and `--json` always returns the full result (items, per-action
`summary`, and per-kind `breakdown`).

Each declared resource is classified with a marker: `+` create (absent), `~` configure (additive
change to an existing resource), `=` noop (already exists, left untouched), or `?` unknown (live
state cannot be inspected read-only, e.g. before `cephdecl-admin` is bootstrapped). On a host with
no cluster yet, `plan` previews the Day-0 bootstrap; against an existing cluster it inspects live
hosts, services, and RGW resources read-only and verifies the live FSID matches the target. Exit
code is `0` on success, non-zero on a validation or connection error.

A complete split-manifest layout and apply recipes live in [`examples/manifests/`](examples/manifests/).
A minimal single-file manifest:

```yaml
---
kind: ClusterSpec
spec:
  fsid: "588a44b8-db80-4573-820f-b2f4c4d0268a"
  image: "quay.io/ceph/ceph:v19.2.0"
  bootstrap_host:
    hostname: "ceph-01"
    mon_ip: "192.168.122.50"
  network:
    public_network: "192.168.122.0/24"
---
service_type: host
hostname: "ceph-02"
addr: "192.168.122.51"
labels: ["_admin", "osd"]
---
service_type: osd
service_id: "default_drive_group"
placement:
  host_pattern: '*'
spec:
  data_devices:
    all: true
```

### Logical resources (post-readiness)

Beyond native cephadm specs, a manifest may declare logical resources, provisioned in an extra
`resources` stage once the cluster is ready. Supported kinds: `RGWUser`, `RGWAccount`,
`RGWAccountUser`, and `RGWBucket`.

- **Create-if-absent.** A declared resource is created if missing and left untouched if it already
  exists, so re-running `apply` is safe. In-place edits and deletions are planned for a future release.
- **Zero setup.** `cephdecl` provisions a dedicated `cephdecl-admin` user and discovers a running RGW
  endpoint (honoring TLS) on its own, over the RGW Admin Ops API (plus S3 `PutBucket` for buckets).
- **No secret leakage.** RGW access/secret keys stay in memory — never logged, returned in errors, or
  written to run state.

#### `RGWUser` — standalone user

```yaml
kind: RGWUser
spec:
  uid: "app-user"            # required, unique within the manifest
  display_name: "App User"   # required
  email: "app@example.com"   # optional
  max_buckets: 1000          # optional (omit = RGW default, -1 = unlimited)
  suspended: false           # optional
  caps: "buckets=read"       # optional ("type=perm;type=perm")
  generate_key: true         # optional (default true on create)
  service_id: "foo"          # optional: target rgw.<service_id>
```

#### `RGWAccount` + `RGWAccountUser` — IAM accounts

Accounts are created before their users; each account user is bound to an account that is either
declared in the same manifest or already present on the cluster (verified at apply time).

```yaml
kind: RGWAccount
spec:
  id: "RGW00000000000000001"           # "RGW" + 17 digits
  name: "analytics"
  email: "analytics@example.com"       # optional; globally unique across accounts
  tenant: ""                           # optional; immutable once created
  max_users: 100                       # optional limits (nil = default, -1 = unlimited)
---
kind: RGWAccountUser
spec:
  uid: "acct-root"
  display_name: "acct-root"            # IAM UserName: ^[A-Za-z0-9_+=,.@-]+$ (no spaces)
  account_id: "RGW00000000000000001"   # must match an existing or declared account
  account_root: true                   # false/omitted = non-root IAM user
  tenant: ""                           # optional; must match the account's tenant
  # email / max_buckets / suspended / caps / generate_key / service_id as for RGWUser
```

#### `RGWBucket` — S3 buckets

Buckets are created after their owner (declared here or pre-existing), so ordering is irrelevant. The
optional `versioning`, `object_lock`, and `quota` blocks apply **only at creation**.

```yaml
kind: RGWBucket
spec:
  name: "app-data"           # required; valid S3 bucket name (3-63 chars, lowercase, no IPv4)
  owner: "app-user"          # required; UID of an RGWUser or RGWAccountUser
  tenant: ""                 # optional; must match the owner's tenant
  placement_target: ""       # optional; RGW placement rule name
  service_id: "foo"          # optional: target rgw.<service_id>
  versioning: "Enabled"      # optional: "Enabled" | "Suspended"
  object_lock:               # optional (Object Lock keeps versioning enabled)
    enabled: true
    mode: "COMPLIANCE"       # optional: "GOVERNANCE" | "COMPLIANCE" (needs a retention period)
    retention_days: 365      # optional; exactly one of retention_days / retention_years
  quota:                     # optional; at least one of the two
    max_size: "500GiB"       # bytes integer, -1 (unlimited), or unit string (KiB..PiB, KB..PB)
    max_objects: 5000000     # -1 for unlimited
```

### Running an apply

Apply it (background by default), then watch the run:

```sh
# Detached apply: validates, acquires the per-FSID lock, spawns a worker, returns.
cephdecl apply -f manifest.yaml

# Run inline instead of detaching.
cephdecl apply -f manifest.yaml --foreground

# Tunables (defaults shown).
cephdecl apply -f manifest.yaml \
  --config /etc/ceph/ceph.conf \
  --keyring /etc/ceph/ceph.client.admin.keyring \
  --min-osds -1 \
  --host-batch-size 25 \
  --timeout 15m \
  --log-format text   # or json
```

#### Day-2 applies against an existing cluster

A manifest may omit `ClusterSpec` entirely to target a cluster that is already bootstrapped (the
`bootstrap` stage is skipped and the live FSID is verified in `connect`). Supply the FSID with
`--fsid`, or pin it in the manifest with a `kind: ClusterRef` document:

```sh
# Pass the FSID explicitly (e.g. applying just the RGW resources).
cephdecl apply -f examples/manifests/rgw/ --fsid 588a44b8-db80-4573-820f-b2f4c4d0268a

# Or pin it in the manifest with ClusterRef and apply the file on its own.
cephdecl apply -f examples/standalone/day2-rgw.yaml
```

```yaml
# A ClusterRef pins the target cluster by FSID without redeclaring (or bootstrapping) it.
kind: ClusterRef
spec:
  fsid: "588a44b8-db80-4573-820f-b2f4c4d0268a"
```

If no `ClusterSpec`, `--fsid`, or `ClusterRef` is given and exactly one Ceph cluster exists on the
host, its FSID is auto-detected; with zero or several, `cephdecl` asks you to specify one.

Detection is by read-only filesystem inspection (never a `cephadm` call), so it recognises clusters
bootstrapped **outside** `cephdecl` too — by `cephadm bootstrap`, `cephadm-ansible`, and the like.
`cephdecl` finds them under `/var/lib/ceph/<fsid>` and `/etc/ceph/ceph.conf`, and resolves the config
and keyring automatically (use `--config` / `--keyring` to override). `apply`, `plan`, and `status`
all behave identically on such a cluster.

Check on the run (defaults to the one local cluster; `--fsid` disambiguates several):

```sh
cephdecl status                       # one-shot summary
cephdecl status --watch               # or -w: live-refreshing; exit 0 ok / 1 failed
cephdecl status --services            # aligned table of all services
cephdecl status --json                # single machine-readable JSON document
cephdecl status --events 25           # show more recent events
cephdecl status --logs --follow       # raw cephadm bootstrap.log, tail -f style
cephdecl status --logs --tail 100     # last 100 lines of the bootstrap log

# Target a specific cluster explicitly.
cephdecl status --fsid 588a44b8-db80-4573-820f-b2f4c4d0268a
cephdecl status --manifest manifest.yaml   # resolve the FSID from a manifest

cephdecl version                      # build + Go + librados versions (also --version)
```

Per-run state lives under `/var/lib/cephdecl/runs/<fsid>/`: the atomic `state.json`,
`events.jsonl`, the raw `bootstrap.log`, the `apply.lock` flock held for the worker's life,
and `worker.stderr`. Override the root with `--state-dir DIR` on both `apply` and `status`.

## Using with Terraform

`cephdecl` can be driven straight from Terraform for Day-0/Day-1 bootstrap and additive Day-2
applies — no drift reconciliation, no destructive teardown. The example in
[`examples/terraform/`](examples/terraform/) uses only Terraform's built-in `terraform_data`
resource (`file` + `remote-exec` provisioners) to stage manifests on the bootstrap host over SSH,
run `cephdecl apply`, and stream `cephdecl status --watch` into the apply output. There are no
third-party providers.

```sh
cd examples/terraform
cp terraform.tfvars.example terraform.tfvars   # set bootstrap_host, ssh_*, etc.
terraform init
terraform apply
```

For a fresh VM without the RPM, set `cephdecl_binary_path` (e.g. `../../bin/cephdecl`) to upload and
install a locally-compiled binary first. Editing a manifest re-triggers an additive `cephdecl apply`
on the next `terraform apply`. `terraform destroy` only drops the `terraform_data` record from state
— it does **not** touch the Ceph cluster. See [`examples/terraform/README.md`](examples/terraform/README.md)
for the full workflow.

## RPM Packaging

The build is reproducible and offline: `make dist` stages a clean copy of the tree, runs
`go mod vendor` inside it, and writes a tarball; the RPM `%build` compiles strictly from the
vendored sources (PIE, trimmed, no network).

```sh
make dist      # -> dist/cephdecl-<version>.tar.gz (vendored)
make srpm      # -> dist/rpmbuild/SRPMS/cephdecl-<version>-<release>.src.rpm
make rpm       # -> dist/rpmbuild/RPMS/<arch>/cephdecl-<version>-<release>.<arch>.rpm
```

Version and release are derived automatically (version from git, release `1`), and both are
overridable. A leading `v` is stripped and a pre-release tag is normalized to RPM tilde form
(`v0.2.0-rc1` becomes `0.2.0~rc1`):

```sh
make rpm VERSION=v0.2.0-rc1 RPM_RELEASE=2
```

Install and verify on a target host:

```sh
sudo dnf install -y ./dist/rpmbuild/RPMS/x86_64/cephdecl-*.x86_64.rpm
cephdecl version

# Inspect the package metadata without installing.
rpm -qp --requires ./dist/rpmbuild/RPMS/x86_64/cephdecl-*.x86_64.rpm   # librados.so.2
rpm -qp --list     ./dist/rpmbuild/RPMS/x86_64/cephdecl-*.x86_64.rpm   # /usr/bin/cephdecl, tmpfiles.d
```

The package installs `/usr/bin/cephdecl` and a tmpfiles config
(`/usr/lib/tmpfiles.d/cephdecl.conf`) that creates `/var/lib/cephdecl` (`0700`) on install. Only
`librados.so.2` (the cgo-linked client library) is a declared runtime dependency. `cephadm` is
**not** an RPM dependency: it is tied to a specific Ceph release, so you install the `cephadm`
matching the Ceph version you intend to deploy, and cephdecl shells out to whatever is on `PATH`.
