# llm-gateway on Azure Container Apps, calling Azure OpenAI with a managed identity.
#
#   client --HTTPS--> Container App (llm-gateway) --Entra token (user-assigned identity)--> Azure OpenAI
#                       | secrets: Key Vault references, resolved by the same identity
#                       | logs: Log Analytics (container console and system logs, OpenAI audit logs)
#
# No Azure OpenAI key exists: local (key) auth is disabled on the account, and the gateway's
# identity holds "Cognitive Services OpenAI User" on that one account (inference only; it cannot
# deploy models or list keys).

data "azurerm_client_config" "current" {}

locals {
  suffix   = substr(md5("${data.azurerm_client_config.current.subscription_id}/${var.name}"), 0, 6)
  fallback = var.openai_fallback_api_key != null

  # The gateway's config file. It holds key hashes and routing, no secrets, but it lives in Key
  # Vault with the fallback key so that every runtime input has one place and one access policy.
  gateway_config = jsonencode({
    listen         = ":8080"
    metrics_listen = ":9090"
    providers = concat(
      [{
        name            = "azure"
        kind            = "azure"
        base_url        = azurerm_cognitive_account.openai.endpoint
        auth            = "entra"
        api_version     = "v1"
        timeout_seconds = 60
      }],
      local.fallback ? [{
        name            = "openai"
        kind            = "openai"
        base_url        = "https://api.openai.com/v1"
        api_key_env     = "OPENAI_API_KEY"
        timeout_seconds = 60
      }] : [],
    )
    routes = {
      smart = {
        targets = concat(
          [{ provider = "azure", model = var.model.deployment }],
          local.fallback ? [{ provider = "openai", model = var.model.name }] : [],
        )
      }
    }
    keys = [for id, hash in var.client_key_sha256 : { id = id, sha256 = hash, routes = ["*"], rpm = 600, tpm = 1000000 }]
  })
}

resource "azurerm_resource_group" "this" {
  name     = "rg-${var.name}"
  location = var.location
  tags     = var.tags
}

resource "azurerm_log_analytics_workspace" "this" {
  name                = "log-${var.name}"
  location            = azurerm_resource_group.this.location
  resource_group_name = azurerm_resource_group.this.name
  sku                 = "PerGB2018"
  retention_in_days   = var.log_retention_days
  tags                = var.tags
}

resource "azurerm_user_assigned_identity" "gateway" {
  name                = "id-${var.name}-gateway"
  location            = azurerm_resource_group.this.location
  resource_group_name = azurerm_resource_group.this.name
  tags                = var.tags
}

# --- Azure OpenAI ---

resource "azurerm_cognitive_account" "openai" {
  name                = "oai-${var.name}-${local.suffix}"
  location            = azurerm_resource_group.this.location
  resource_group_name = azurerm_resource_group.this.name
  kind                = "OpenAI"
  sku_name            = "S0"
  # Entra ID tokens are only accepted on the custom subdomain endpoint.
  custom_subdomain_name = "oai-${var.name}-${local.suffix}"
  # No keys: every call must carry an Entra token for an identity with a data-plane role.
  local_auth_enabled = false
  tags               = var.tags
}

resource "azurerm_cognitive_deployment" "chat" {
  name                 = var.model.deployment
  cognitive_account_id = azurerm_cognitive_account.openai.id
  model {
    format  = "OpenAI"
    name    = var.model.name
    version = var.model.version
  }
  sku {
    name     = var.model.sku
    capacity = var.model.capacity
  }
}

resource "azurerm_role_assignment" "gateway_openai_user" {
  scope                = azurerm_cognitive_account.openai.id
  role_definition_name = "Cognitive Services OpenAI User"
  principal_id         = azurerm_user_assigned_identity.gateway.principal_id
  principal_type       = "ServicePrincipal"
}

resource "azurerm_monitor_diagnostic_setting" "openai" {
  name                       = "to-log-analytics"
  target_resource_id         = azurerm_cognitive_account.openai.id
  log_analytics_workspace_id = azurerm_log_analytics_workspace.this.id
  enabled_log {
    category_group = "audit"
  }
  enabled_metric {
    category = "AllMetrics"
  }
}

# --- Key Vault: the gateway config and the optional fallback key ---

resource "azurerm_key_vault" "this" {
  name                       = "kv-${var.name}-${local.suffix}"
  location                   = azurerm_resource_group.this.location
  resource_group_name        = azurerm_resource_group.this.name
  tenant_id                  = data.azurerm_client_config.current.tenant_id
  sku_name                   = "standard"
  rbac_authorization_enabled = true # Azure RBAC, not vault access policies
  purge_protection_enabled   = true
  soft_delete_retention_days = 7
  tags                       = var.tags
}

# Whoever runs Terraform writes the secrets; the gateway can only read them.
resource "azurerm_role_assignment" "deployer_secrets_officer" {
  scope                = azurerm_key_vault.this.id
  role_definition_name = "Key Vault Secrets Officer"
  principal_id         = data.azurerm_client_config.current.object_id
}

resource "azurerm_role_assignment" "gateway_secrets_user" {
  scope                = azurerm_key_vault.this.id
  role_definition_name = "Key Vault Secrets User"
  principal_id         = azurerm_user_assigned_identity.gateway.principal_id
  principal_type       = "ServicePrincipal"
}

resource "azurerm_key_vault_secret" "gateway_config" {
  name         = "gateway-config"
  value        = local.gateway_config
  key_vault_id = azurerm_key_vault.this.id
  content_type = "application/json"
  depends_on   = [azurerm_role_assignment.deployer_secrets_officer]
}

resource "azurerm_key_vault_secret" "openai_fallback" {
  count        = local.fallback ? 1 : 0
  name         = "openai-api-key"
  value        = var.openai_fallback_api_key
  key_vault_id = azurerm_key_vault.this.id
  depends_on   = [azurerm_role_assignment.deployer_secrets_officer]
}

# --- Container Apps ---

resource "azurerm_container_app_environment" "this" {
  name                       = "cae-${var.name}"
  location                   = azurerm_resource_group.this.location
  resource_group_name        = azurerm_resource_group.this.name
  log_analytics_workspace_id = azurerm_log_analytics_workspace.this.id
  tags                       = var.tags
}

resource "azurerm_container_app" "gateway" {
  name                         = "ca-${var.name}-gateway"
  container_app_environment_id = azurerm_container_app_environment.this.id
  resource_group_name          = azurerm_resource_group.this.name
  revision_mode                = "Single"
  tags                         = var.tags

  identity {
    type         = "UserAssigned"
    identity_ids = [azurerm_user_assigned_identity.gateway.id]
  }

  # Key Vault references, resolved by the gateway's identity: the values never sit in the app's
  # configuration. versionless_id follows secret rotation.
  secret {
    name                = "gateway-config"
    key_vault_secret_id = azurerm_key_vault_secret.gateway_config.versionless_id
    identity            = azurerm_user_assigned_identity.gateway.id
  }
  dynamic "secret" {
    for_each = azurerm_key_vault_secret.openai_fallback
    content {
      name                = "openai-api-key"
      key_vault_secret_id = secret.value.versionless_id
      identity            = azurerm_user_assigned_identity.gateway.id
    }
  }

  ingress {
    external_enabled           = true
    target_port                = 8080
    transport                  = "auto"
    allow_insecure_connections = false # plain HTTP is redirected to HTTPS; TLS terminates at the ingress
    traffic_weight {
      latest_revision = true
      percentage      = 100
    }
    dynamic "ip_security_restriction" {
      for_each = var.allowed_ingress_cidrs
      content {
        name             = "allow-${ip_security_restriction.key}"
        action           = "Allow"
        ip_address_range = ip_security_restriction.value
      }
    }
  }

  template {
    min_replicas = 1 # rate limits and cache are per replica; see the README
    max_replicas = 3
    # Secrets mounted as files, one per secret name: /config/gateway-config.
    volume {
      name         = "config"
      storage_type = "Secret"
    }
    container {
      name   = "gateway"
      image  = var.image
      cpu    = 0.5
      memory = "1Gi"
      args   = ["-config", "/config/gateway-config"]
      volume_mounts {
        name = "config"
        path = "/config"
      }
      # Selects the user-assigned identity at the identity endpoint (Container Apps injects
      # IDENTITY_ENDPOINT and IDENTITY_HEADER).
      env {
        name  = "AZURE_CLIENT_ID"
        value = azurerm_user_assigned_identity.gateway.client_id
      }
      dynamic "env" {
        for_each = azurerm_key_vault_secret.openai_fallback
        content {
          name        = "OPENAI_API_KEY"
          secret_name = "openai-api-key"
        }
      }
      liveness_probe {
        transport = "HTTP"
        port      = 8080
        path      = "/healthz"
      }
      readiness_probe {
        transport = "HTTP"
        port      = 8080
        path      = "/healthz"
      }
    }
  }

  # The identity must be able to read the secrets before the first revision starts.
  depends_on = [azurerm_role_assignment.gateway_secrets_user, azurerm_role_assignment.gateway_openai_user]
}
