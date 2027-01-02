terraform {
  required_version = ">= 1.5"
  required_providers { aws = { source = "hashicorp/aws", version = "~> 5.0" } }
}
variable "rows" {
  type    = map(object({ size = number, tags = list(string) }))
  default = {}
  validation {
    condition     = alltrue([for r in values(var.rows) : r.size > 0 && r.size < 9])
    error_message = "Sizes lie between 1 and 8."
  }
}
locals {
  kept  = { for k, r in var.rows : k => upper(k) if r.size > 1 && (length(r.tags) > 0 || k == "a") }
  label = length(local.kept) > 3 ? "many" : "few"
  text  = "%{ if local.label == "few" }small%{ else }big%{ endif } ${local.label}"
}
resource "aws_instance" "web" {
  for_each      = var.rows
  instance_type = each.value.size > 3 ? "t3.large" : "t3.small"
  dynamic "ebs_block_device" {
    for_each = each.value.tags
    content { device_name = ebs_block_device.value }
  }
  user_data = <<-EOT
    echo ${each.key}
  EOT
  lifecycle { ignore_changes = [tags["a"], ami] }
}
