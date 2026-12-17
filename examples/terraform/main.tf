locals {
  # Normalize the local manifest directory (strip a trailing slash so path joins are clean).
  manifest_root = trimsuffix(var.manifest_dir, "/")

  # Match cephdecl's directory loader: all *.yaml / *.yml files, walked recursively and sorted
  # for a stable ordering. Hidden files and non-YAML (e.g. README.md) are naturally excluded.
  manifest_files = sort(tolist(setunion(
    fileset(local.manifest_root, "**/*.yaml"),
    fileset(local.manifest_root, "**/*.yml"),
  )))

  # Deterministic content hash: changes whenever any manifest's path or content changes, which
  # is what re-triggers an additive `cephdecl apply`.
  manifests_hash = sha256(join("\n", [
    for file in local.manifest_files : "${file}:${filesha256("${local.manifest_root}/${file}")}"
  ]))

  # cephdecl always runs as root; prefix with sudo when connecting as a non-root user.
  sudo = var.ssh_user == "root" ? "" : "sudo "

  # Optional `--fsid` suffix shared by apply and status.
  fsid_flag = var.fsid != "" ? " --fsid ${var.fsid}" : ""
}

# Optional: upload and install a locally-compiled cephdecl binary onto a fresh VM that does not
# yet have the RPM installed. Skipped entirely when `cephdecl_binary_path` is empty.
resource "terraform_data" "install_cephdecl" {
  count = var.cephdecl_binary_path != "" ? 1 : 0

  triggers_replace = [
    var.bootstrap_host,
    filesha256(var.cephdecl_binary_path),
  ]

  connection {
    type        = "ssh"
    host        = var.bootstrap_host
    user        = var.ssh_user
    private_key = file(pathexpand(var.ssh_private_key_path))
  }

  # Upload into the SSH user's home (owner-only), not world-writable /tmp, to avoid a
  # cross-user symlink/TOCTOU swap of the uploaded binary.
  provisioner "file" {
    source      = var.cephdecl_binary_path
    destination = "cephdecl.upload"
  }

  # Install from a race-safe, private mktemp directory and clean up unconditionally via trap.
  provisioner "remote-exec" {
    inline = [
      <<-EOT
        set -eu
        stage="$(mktemp -d)"
        chmod 700 "$stage"
        trap 'rm -rf "$stage" "$HOME/cephdecl.upload"' EXIT
        mv "$HOME/cephdecl.upload" "$stage/cephdecl"
        ${local.sudo}install -m 0755 "$stage/cephdecl" /usr/local/bin/cephdecl
        cephdecl version
      EOT
    ]
  }
}

# Stage the manifests on the host and run an additive `cephdecl apply`, then stream live stage
# progress with `cephdecl status --watch` so it surfaces directly in `terraform apply` output.
resource "terraform_data" "cephdecl_deploy" {
  depends_on = [terraform_data.install_cephdecl]

  triggers_replace = [
    var.bootstrap_host,
    var.fsid,
    var.remote_manifest_dir,
    local.manifests_hash,
  ]

  connection {
    type        = "ssh"
    host        = var.bootstrap_host
    user        = var.ssh_user
    private_key = file(pathexpand(var.ssh_private_key_path))
  }

  # 1. Prepare a private (0700), owner-only staging directory in the SSH user's home for the
  #    `file` upload below — not world-writable /tmp, so no other local user can pre-plant it.
  provisioner "remote-exec" {
    inline = [
      <<-EOT
        set -eu
        rm -rf "$HOME/cephdecl-manifests.upload"
        mkdir -m 700 -p "$HOME/cephdecl-manifests.upload"
      EOT
    ]
  }

  # 2. Upload the local manifest directory's contents into the staging directory.
  provisioner "file" {
    source      = "${local.manifest_root}/"
    destination = "cephdecl-manifests.upload"
  }

  # 3. Copy the staged manifests into their final location from a race-safe mktemp directory, then
  #    apply and watch. Everything is cleaned up unconditionally via trap. `apply` detaches a
  #    background worker and returns; `status --watch` blocks on the run and exits 0 on success /
  #    1 on failure, so Terraform fails loudly if the cluster does not converge. All shell variable
  #    interpolations are quoted.
  provisioner "remote-exec" {
    inline = [
      <<-EOT
        set -eu
        stage="$(mktemp -d)"
        chmod 700 "$stage"
        trap 'rm -rf "$stage" "$HOME/cephdecl-manifests.upload"' EXIT
        cp -a "$HOME/cephdecl-manifests.upload/." "$stage/"
        ${local.sudo}rm -rf "${var.remote_manifest_dir}"
        ${local.sudo}mkdir -p "${var.remote_manifest_dir}"
        ${local.sudo}cp -a "$stage/." "${var.remote_manifest_dir}/"
        ${local.sudo}cephdecl apply -f "${var.remote_manifest_dir}"${local.fsid_flag}
        ${local.sudo}cephdecl status --watch${local.fsid_flag}
      EOT
    ]
  }
}
