# Driving `cephdecl` from Terraform

This example runs `cephdecl` on a Ceph bootstrap host over SSH using only Terraform's built-in
`terraform_data` resource with the `file` and `remote-exec` provisioners. There are **no
third-party providers** — nothing to download, no provider lockfile.

Terraform here is a thin driver for Day-0/Day-1 bootstrap and additive Day-2 applies. It does **not**
model the Ceph cluster as Terraform state and does **not** reconcile drift. `cephdecl apply` is
idempotent and additive (create-if-absent); re-running is always safe.

## What it does

1. (Optional) Uploads a locally-compiled `cephdecl` binary and installs it to
   `/usr/local/bin/cephdecl` — only when `cephdecl_binary_path` is set (for fresh VMs without the
   RPM).
2. Stages your local manifest directory onto the host and copies it into `remote_manifest_dir`.
3. Runs `cephdecl apply -f <remote_manifest_dir> [--fsid <fsid>]`, then
   `cephdecl status --watch [--fsid <fsid>]` so live stage progress streams directly into your
   `terraform apply` output. The watch exits non-zero if the cluster fails to converge, so Terraform
   fails loudly.

## Prerequisites

- Terraform `>= 1.10.0` (or OpenTofu).
- SSH access to the bootstrap host as `root` or a passwordless-`sudo` user, using a private key.
- `cephadm` present on the host, and either `cephdecl` already installed (via RPM) **or** a locally
  compiled binary (`make build` in the repo root → `bin/cephdecl`) to upload via
  `cephdecl_binary_path`.

## Usage

```sh
cd examples/terraform
cp terraform.tfvars.example terraform.tfvars   # edit bootstrap_host, ssh_*, etc.

terraform init          # no providers to fetch; initializes the working dir
terraform apply         # stages manifests, applies, and streams status --watch
```

Point `manifest_dir` at any directory of `cephdecl` manifests. It defaults to
[`../manifests`](../manifests/), the split-manifest example shipped in this repo.

> **Heads-up:** `bootstrap_host` (this module's SSH target) and the values inside the manifest's
> `ClusterSpec` are separate and must be set independently — Terraform does **not** rewrite the
> manifest. In particular, `bootstrap_host.mon_ip`, `bootstrap_host.hostname`, and
> `network.public_network` in `cluster.yaml` must match your actual VM (the `mon_ip` is the address
> the Ceph mon binds to *on the host*, which for a single-node VM is usually the same IP you set as
> `bootstrap_host`). Rather than editing the shipped `../manifests/` in place, copy it to your own
> directory, edit those fields there, and point `manifest_dir` at your copy.

## Re-triggering an apply

`terraform_data.cephdecl_deploy` is keyed on `bootstrap_host`, `fsid`, `remote_manifest_dir`, and a
content hash of every `*.yaml`/`*.yml` file under `manifest_dir`. Edit a manifest and the next
`terraform apply` re-runs `cephdecl apply` (additive — it only creates what is missing and leaves
existing resources untouched). Unchanged manifests produce no changes.

## `terraform destroy` is non-destructive

`terraform destroy` only removes the `terraform_data` records from Terraform state. It runs **no**
teardown provisioners and does **not** touch the Ceph cluster, its hosts, services, or data.
Removing the cluster is deliberately out of scope — tear it down with Ceph's own tooling.
