variable "bootstrap_host" {
  description = "IP address or hostname of the target/bootstrap Ceph node that cephdecl runs on."
  type        = string

  validation {
    condition     = length(trimspace(var.bootstrap_host)) > 0
    error_message = "bootstrap_host must be a non-empty IP address or hostname."
  }
}

variable "ssh_user" {
  description = "SSH user on the bootstrap host (root, or a passwordless-sudo user). cephdecl itself runs as root."
  type        = string
  default     = "root"
}

variable "ssh_private_key_path" {
  description = "Local path to the SSH private key used to connect. Never store raw key material in .tf or .tfvars files."
  type        = string
  default     = "~/.ssh/id_rsa"
}

variable "manifest_dir" {
  description = "Local directory containing the cephdecl .yaml/.yml manifests to deploy (walked recursively, like `cephdecl apply -f <dir>`)."
  type        = string
  default     = "../manifests"
}

variable "fsid" {
  description = "Optional cluster FSID. When set it is passed as `--fsid` to apply/status; leave empty to let cephdecl resolve it from the manifest."
  type        = string
  default     = ""

  validation {
    condition     = var.fsid == "" || can(regex("^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$", var.fsid))
    error_message = "fsid must be empty or a valid UUID (e.g. 588a44b8-db80-4573-820f-b2f4c4d0268a)."
  }
}

variable "cephdecl_binary_path" {
  description = "Optional local path to a compiled cephdecl binary to upload and install to /usr/local/bin/cephdecl. Leave empty when cephdecl is already installed (e.g. via RPM)."
  type        = string
  default     = ""
}

variable "remote_manifest_dir" {
  description = "Destination directory for the manifests on the target host."
  type        = string
  default     = "/etc/cephdecl/manifests"
}
