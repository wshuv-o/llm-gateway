variable "name" {
  description = "Prefix for every resource name (lower-case letters and digits)."
  type        = string
  default     = "llmgw"
  validation {
    condition     = can(regex("^[a-z][a-z0-9]{2,11}$", var.name))
    error_message = "The name must be 3-12 lower-case letters or digits, starting with a letter (it is used in globally unique names)."
  }
}

variable "location" {
  description = "Region for the gateway and the Azure OpenAI account. It must offer the chosen model."
  type        = string
  default     = "swedencentral"
}

variable "image" {
  description = "Gateway container image, pinned by digest, e.g. ghcr.io/wshuv-o/llm-gateway@sha256:..."
  type        = string
  validation {
    condition     = can(regex("@sha256:[0-9a-f]{64}$", var.image))
    error_message = "Pin the image by digest (...@sha256:<64 hex>), so a re-pushed tag cannot change what runs."
  }
}

variable "model" {
  description = "Azure OpenAI model to deploy. The deployment name is what gateway routes use as \"model\"."
  type = object({
    deployment = string
    name       = string
    version    = string
    sku        = optional(string, "GlobalStandard")
    capacity   = optional(number, 10) # thousands of tokens per minute
  })
  default = {
    deployment = "gpt-4o-prod"
    name       = "gpt-4o"
    version    = "2024-11-20"
  }
}

variable "client_key_sha256" {
  description = "SHA-256 of each client key (llm-gateway new-key prints them), by key id. Hashes, not keys."
  type        = map(string)
  validation {
    condition     = length(var.client_key_sha256) > 0 && alltrue([for h in values(var.client_key_sha256) : can(regex("^[0-9a-f]{64}$", h))])
    error_message = "Give at least one key, each as 64 lower-case hex characters (the sha256 line of llm-gateway new-key)."
  }
}

variable "openai_fallback_api_key" {
  description = "Optional api.openai.com key for a fallback target. Null: Azure only, and no API key exists anywhere."
  type        = string
  default     = null
  sensitive   = true
}

variable "allowed_ingress_cidrs" {
  description = "CIDRs allowed to reach the gateway. Empty: open to the internet (clients still need a gateway key)."
  type        = list(string)
  default     = []
}

variable "log_retention_days" {
  description = "Log Analytics retention."
  type        = number
  default     = 30
}

variable "tags" {
  description = "Tags on every resource."
  type        = map(string)
  default     = { app = "llm-gateway" }
}
