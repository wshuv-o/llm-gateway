# terraform test, with a mocked azurerm provider: no Azure account or credentials needed.
# These check what the configuration asks Azure for. They cannot show that Azure accepts it.

mock_provider "azurerm" {
  mock_data "azurerm_client_config" {
    defaults = {
      tenant_id       = "00000000-0000-0000-0000-000000000001"
      subscription_id = "00000000-0000-0000-0000-000000000002"
      object_id       = "00000000-0000-0000-0000-000000000003"
      client_id       = "00000000-0000-0000-0000-000000000004"
    }
  }
  # Valid-looking ARM IDs, because downstream resources parse them.
  mock_resource "azurerm_resource_group" {
    defaults = { id = "/subscriptions/00000000-0000-0000-0000-000000000002/resourceGroups/rg-llmgw" }
  }
  mock_resource "azurerm_user_assigned_identity" {
    defaults = {
      id           = "/subscriptions/00000000-0000-0000-0000-000000000002/resourceGroups/rg-llmgw/providers/Microsoft.ManagedIdentity/userAssignedIdentities/id-llmgw-gateway"
      principal_id = "11111111-1111-1111-1111-111111111111"
      client_id    = "22222222-2222-2222-2222-222222222222"
    }
  }
  mock_resource "azurerm_cognitive_account" {
    defaults = {
      id       = "/subscriptions/00000000-0000-0000-0000-000000000002/resourceGroups/rg-llmgw/providers/Microsoft.CognitiveServices/accounts/oai-llmgw"
      endpoint = "https://oai-llmgw-abc123.openai.azure.com/"
    }
  }
  mock_resource "azurerm_key_vault" {
    defaults = {
      id        = "/subscriptions/00000000-0000-0000-0000-000000000002/resourceGroups/rg-llmgw/providers/Microsoft.KeyVault/vaults/kv-llmgw"
      vault_uri = "https://kv-llmgw.vault.azure.net/"
    }
  }
  mock_resource "azurerm_key_vault_secret" {
    defaults = {
      id             = "https://kv-llmgw.vault.azure.net/secrets/gateway-config/0123456789abcdef0123456789abcdef"
      versionless_id = "https://kv-llmgw.vault.azure.net/secrets/gateway-config"
    }
  }
  mock_resource "azurerm_log_analytics_workspace" {
    defaults = {
      id = "/subscriptions/00000000-0000-0000-0000-000000000002/resourceGroups/rg-llmgw/providers/Microsoft.OperationalInsights/workspaces/log-llmgw"
    }
  }
  mock_resource "azurerm_container_app_environment" {
    defaults = {
      id = "/subscriptions/00000000-0000-0000-0000-000000000002/resourceGroups/rg-llmgw/providers/Microsoft.App/managedEnvironments/cae-llmgw"
    }
  }
}

variables {
  image             = "ghcr.io/wshuv-o/llm-gateway@sha256:0000000000000000000000000000000000000000000000000000000000000000"
  client_key_sha256 = { "internal-tools" = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" }
}

run "openai_account_is_keyless" {
  command = apply

  assert {
    condition     = azurerm_cognitive_account.openai.local_auth_enabled == false
    error_message = "Key (local) auth must be disabled on the Azure OpenAI account."
  }
  assert {
    condition     = azurerm_cognitive_account.openai.kind == "OpenAI" && azurerm_cognitive_account.openai.custom_subdomain_name != null
    error_message = "Entra ID auth needs an OpenAI account with a custom subdomain."
  }
}

run "gateway_identity_has_only_inference_role_on_the_account" {
  command = apply

  assert {
    condition     = azurerm_role_assignment.gateway_openai_user.role_definition_name == "Cognitive Services OpenAI User"
    error_message = "The gateway gets the inference role, not Contributor."
  }
  assert {
    condition     = azurerm_role_assignment.gateway_openai_user.scope == azurerm_cognitive_account.openai.id
    error_message = "The role is scoped to the one OpenAI account."
  }
  assert {
    condition     = azurerm_role_assignment.gateway_openai_user.principal_id == azurerm_user_assigned_identity.gateway.principal_id
    error_message = "The role goes to the gateway's user-assigned identity."
  }
  assert {
    condition     = azurerm_role_assignment.gateway_secrets_user.role_definition_name == "Key Vault Secrets User" && azurerm_role_assignment.gateway_secrets_user.principal_id == azurerm_user_assigned_identity.gateway.principal_id
    error_message = "The gateway can read, not write, Key Vault secrets."
  }
}

run "container_app_uses_the_identity_and_no_keys" {
  command = apply

  assert {
    condition     = azurerm_container_app.gateway.identity[0].type == "UserAssigned" && contains(azurerm_container_app.gateway.identity[0].identity_ids, azurerm_user_assigned_identity.gateway.id)
    error_message = "The app runs as the user-assigned identity."
  }
  assert {
    condition     = one([for e in azurerm_container_app.gateway.template[0].container[0].env : e.value if e.name == "AZURE_CLIENT_ID"]) == azurerm_user_assigned_identity.gateway.client_id
    error_message = "AZURE_CLIENT_ID must select the user-assigned identity at the identity endpoint."
  }
  assert {
    condition     = alltrue([for s in azurerm_container_app.gateway.secret : s.key_vault_secret_id != null && s.value == null && s.identity == azurerm_user_assigned_identity.gateway.id])
    error_message = "Every app secret is a Key Vault reference resolved by the identity, never an inline value."
  }
  assert {
    condition     = length(azurerm_container_app.gateway.secret) == 1 && length(azurerm_key_vault_secret.openai_fallback) == 0
    error_message = "Without a fallback key, the only secret is the gateway config."
  }
  # The config the gateway will read: Azure via Entra, no api_key_env anywhere.
  assert {
    condition = alltrue([
      for p in jsondecode(azurerm_key_vault_secret.gateway_config.value).providers :
      p.kind == "azure" && p.auth == "entra" && !can(p.api_key_env)
    ])
    error_message = "The gateway config must use Entra auth for Azure and no API keys."
  }
  assert {
    condition     = jsondecode(azurerm_key_vault_secret.gateway_config.value).routes.smart.targets[0].model == "gpt-4o-prod"
    error_message = "Routes use the deployment name as the model."
  }
}

run "ingress_is_https_only" {
  command = apply

  assert {
    condition     = azurerm_container_app.gateway.ingress[0].allow_insecure_connections == false
    error_message = "Ingress must not allow plain HTTP."
  }
  assert {
    condition     = azurerm_container_app.gateway.ingress[0].target_port == 8080 && azurerm_container_app.gateway.ingress[0].external_enabled
    error_message = "Only the API port is exposed; the metrics port stays internal."
  }
  assert {
    condition     = startswith(output.gateway_url, "https://")
    error_message = "The published URL is HTTPS."
  }
}

run "key_vault_and_logging" {
  command = apply

  assert {
    condition     = azurerm_key_vault.this.rbac_authorization_enabled && azurerm_key_vault.this.purge_protection_enabled
    error_message = "Key Vault uses Azure RBAC and purge protection."
  }
  assert {
    condition     = azurerm_container_app_environment.this.log_analytics_workspace_id == azurerm_log_analytics_workspace.this.id
    error_message = "Container logs go to Log Analytics."
  }
  assert {
    condition     = azurerm_monitor_diagnostic_setting.openai.target_resource_id == azurerm_cognitive_account.openai.id && azurerm_monitor_diagnostic_setting.openai.log_analytics_workspace_id == azurerm_log_analytics_workspace.this.id
    error_message = "Azure OpenAI audit logs and metrics go to Log Analytics."
  }
}

run "fallback_key_lives_in_key_vault" {
  command = apply
  variables {
    openai_fallback_api_key = "sk-fallback-test"
  }

  assert {
    condition     = length(azurerm_key_vault_secret.openai_fallback) == 1 && length(azurerm_container_app.gateway.secret) == 2
    error_message = "The fallback key is a Key Vault secret referenced by the app."
  }
  assert {
    condition     = one([for e in azurerm_container_app.gateway.template[0].container[0].env : e.secret_name if e.name == "OPENAI_API_KEY"]) == "openai-api-key"
    error_message = "OPENAI_API_KEY comes from the secret reference, not a literal."
  }
  assert {
    condition     = !strcontains(azurerm_key_vault_secret.gateway_config.value, "sk-fallback-test")
    error_message = "The key must not be copied into the gateway config."
  }
}

run "rejects_unpinned_image" {
  command = plan
  variables {
    image = "ghcr.io/wshuv-o/llm-gateway:latest"
  }
  expect_failures = [var.image]
}

run "rejects_bad_key_hash" {
  command = plan
  variables {
    client_key_sha256 = { "k" = "not-a-hash" }
  }
  expect_failures = [var.client_key_sha256]
}
