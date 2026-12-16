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

  provisioner "file" {
    source      = var.cephdecl_binary_path
    destination = "/tmp/cephdecl"
  }

  provisioner "remote-exec" {
    inline = [
      "${local.sudo}install -m 0755 /tmp/cephdecl /usr/local/bin/cephdecl",
      "rm -f /tmp/cephdecl",
      "cephdecl version",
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

  # 1. Prepare a clean, user-writable staging directory for the `file` upload below.
  provisioner "remote-exec" {
    inline = [
      "rm -rf /tmp/cephdecl-manifests",
      "mkdir -p /tmp/cephdecl-manifests",
    ]
  }

  # 2. Upload the local manifest directory's contents into the staging directory.
  provisioner "file" {
    source      = "${local.manifest_root}/"
    destination = "/tmp/cephdecl-manifests"
  }

  # 3. Install the staged manifests into their final location, clean up staging, then apply and
  #    watch. `apply` detaches a background worker and returns; `status --watch` blocks on the run
  #    and exits 0 on success / 1 on failure, so Terraform fails loudly if the cluster does not
  #    converge.
  provisioner "remote-exec" {
    inline = [
      "${local.sudo}rm -rf ${var.remote_manifest_dir}",
      "${local.sudo}mkdir -p ${var.remote_manifest_dir}",
      "${local.sudo}cp -a /tmp/cephdecl-manifests/. ${var.remote_manifest_dir}/",
      "rm -rf /tmp/cephdecl-manifests",
      "${local.sudo}cephdecl apply -f ${var.remote_manifest_dir}${local.fsid_flag}",
      "${local.sudo}cephdecl status --watch${local.fsid_flag}",
    ]
  }
}
