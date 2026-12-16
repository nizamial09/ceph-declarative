output "bootstrap_host" {
  description = "The target/bootstrap Ceph node cephdecl was driven against."
  value       = var.bootstrap_host
}

output "manifest_files" {
  description = "Sorted list of local manifest files (relative to manifest_dir) that were deployed."
  value       = local.manifest_files
}

output "manifests_hash" {
  description = "Content hash of the deployed manifests; changing it re-triggers an additive cephdecl apply."
  value       = local.manifests_hash
}
