# This example uses only Terraform's built-in `terraform_data` resource and the
# `file` / `remote-exec` provisioners — there are no third-party provider
# dependencies, so no `required_providers` block and no provider lockfile.
terraform {
  required_version = ">= 1.10.0"
}
