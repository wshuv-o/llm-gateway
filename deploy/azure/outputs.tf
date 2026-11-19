output "gateway_url" {
  description = "Base URL for OpenAI SDKs."
  value       = "https://${azurerm_container_app.gateway.ingress[0].fqdn}/v1"
}

output "openai_endpoint" {
  value = azurerm_cognitive_account.openai.endpoint
}

output "gateway_identity_client_id" {
  value = azurerm_user_assigned_identity.gateway.client_id
}

output "log_analytics_workspace_id" {
  value = azurerm_log_analytics_workspace.this.workspace_id
}
