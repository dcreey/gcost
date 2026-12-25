output "service_url" {
  description = "The service's address (private: only the invoker may call it)."
  value       = google_cloud_run_v2_service.killswitch.uri
}

output "mode" {
  value = var.mode
}

output "projects" {
  description = "The projects the service may switch off."
  value       = local.targets
}

output "alerts_console_step" {
  description = "The one step Tofu can't do: point Error Reporting's notifications at the email channel."
  value = var.alert_email == "" ? "Alerts are off: set alert_email to have Error Reporting email you." : join("", [
    "Open https://console.cloud.google.com/errors/notifications?project=${var.guard}, ",
    "choose the channel \"gcost kill switch alerts\" (${var.alert_email}) and Save. ",
    "Google documents only the console for this setting.",
  ])
}
