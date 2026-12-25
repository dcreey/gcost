# The gcost billing kill switch (killswitch/README.md): budgets -> Pub/Sub -> a private Cloud Run
# service that unlinks billing, plus a scheduled usage check. Every part sits in a free tier.
#
# Safety rules, checked by setup_test.go: the guard is never on the service's list; the service
# isn't public (only the invoker may call it); at most 1 instance; CPU only during requests;
# every budget counts cost before credits; every grant is additive (_iam_member) and
# project-scoped, except Billing Account Viewer.

provider "google" {
  project = var.guard
  region  = var.region
}

# The Budget API needs a quota project; bill its calls to the guard, where the API is on.
provider "google" {
  alias                 = "budgets"
  project               = var.guard
  billing_project       = var.guard
  user_project_override = true
}

locals {
  service    = "killswitch"
  topic      = "killswitch-budgets"
  dlt        = "killswitch-dead-letter"
  sub        = "killswitch-push"
  dlsub      = "killswitch-dead-letter-hold"
  job        = "killswitch-check"
  repo       = "cloud-run-source-deploy"
  prefix     = "gcost-killswitch"
  sa_run     = "killswitch-run@${var.guard}.iam.gserviceaccount.com"
  sa_inv     = "killswitch-invoker@${var.guard}.iam.gserviceaccount.com"
  roles      = ["roles/billing.projectManager", "roles/browser", "roles/monitoring.viewer"]
  apis       = ["billingbudgets.googleapis.com", "cloudbilling.googleapis.com", "pubsub.googleapis.com", "run.googleapis.com", "cloudbuild.googleapis.com", "artifactregistry.googleapis.com", "iam.googleapis.com", "monitoring.googleapis.com", "cloudscheduler.googleapis.com"]
  targets    = concat(var.projects, var.test_projects) # never the guard (variable validation)
  amounts    = merge({ for p in var.projects : p => var.project_amount }, { for p in var.test_projects : p => 0.01 })
  grants     = { for pr in setproduct(local.targets, local.roles) : "${pr[0]} ${pr[1]}" => { project = pr[0], role = pr[1] } }
  interval_n = tonumber(regex("^[0-9]+", var.check_interval))
  schedule   = endswith(var.check_interval, "m") ? "*/${local.interval_n} * * * *" : "0 */${local.interval_n} * * *"
  number     = var.create_guard ? google_project.guard[0].number : data.google_project.guard[0].number
  pubsub_sa  = "serviceAccount:service-${local.number}@gcp-sa-pubsub.iam.gserviceaccount.com"
  # Adopting mirrors the live setup exactly (variables.tf, adopt).
  live_shape = var.adopt
  # The service's environment, in the order setup.sh set it; then what the gcloud version lacked.
  env = concat([
    { name = "KILL_MODE", value = var.mode },
    { name = "GUARD_PROJECT", value = var.guard },
    { name = "PROJECTS", value = join(",", local.targets) },
    { name = "PROJECT_BUDGET", value = tostring(var.project_amount) },
    { name = "CHECK_INTERVAL", value = var.check_interval },
    ], local.live_shape ? [] : [
    { name = "TOTAL_BUDGET", value = tostring(var.total_amount) },
    { name = "ALERT_PERCENTS", value = join(",", [for p in var.alert_percents : tostring(p)]) },
    { name = "MAX_BUCKETS", value = tostring(var.max_buckets) },
  ])
  # Budgets email billing admins at the lowest alert percentage; the service acts at 100%.
  thresholds = local.live_shape ? [0.5, 0.9, 1.0] : concat(length(var.alert_percents) == 0 ? [] : [min(var.alert_percents...) / 100], [1.0])
}

# --- The guard project ---

resource "google_project" "guard" {
  count      = var.create_guard ? 1 : 0
  project_id = var.guard
  name       = "gcost kill switch"
  # The billing link is set here (not optional-and-computed: leaving it out would unlink it).
  billing_account = var.billing_account
  # destroy leaves the project and its billing link; delete it yourself (recoverable for 30 days).
  deletion_policy = "ABANDON"
  lifecycle {
    # Where gcloud put it (an organization or folder, if any) isn't this configuration's to move.
    ignore_changes = [org_id, folder_id]
  }
}

data "google_project" "guard" {
  count      = var.create_guard ? 0 : 1
  project_id = var.guard
}

# A guard that existed before: link it (google_project links one this configuration creates).
resource "google_billing_project_info" "guard" {
  count           = var.create_guard ? 0 : 1
  project         = var.guard
  billing_account = var.billing_account
  # It stays linked after destroy.
  deletion_policy = "ABANDON"
}

resource "google_project_service" "api" {
  for_each           = toset(local.apis)
  project            = var.guard
  service            = each.key
  disable_on_destroy = false
  depends_on         = [google_project.guard, google_billing_project_info.guard]
}

# --- Identities and grants ---

resource "google_service_account" "run" {
  account_id   = "killswitch-run"
  display_name = "gcost kill switch"
  depends_on   = [google_project_service.api]
}

resource "google_service_account" "invoker" {
  account_id   = "killswitch-invoker"
  display_name = "gcost kill switch invoker"
  depends_on   = [google_project_service.api]
}

resource "google_project_iam_member" "grant" {
  for_each = local.grants
  project  = each.value.project
  role     = each.value.role
  member   = "serviceAccount:${google_service_account.run.email}"
}

# Google lists it for disabling billing (read-only).
resource "google_billing_account_iam_member" "viewer" {
  billing_account_id = var.billing_account
  role               = "roles/billing.viewer"
  member             = "serviceAccount:${google_service_account.run.email}"
}

# --- Pub/Sub ---

resource "google_pubsub_topic" "budgets" {
  name       = local.topic
  depends_on = [google_project_service.api]
}

resource "google_pubsub_topic" "dead_letter" {
  name       = local.dlt
  depends_on = [google_project_service.api]
}

resource "google_pubsub_subscription" "dead_letter_hold" {
  name                       = local.dlsub
  topic                      = google_pubsub_topic.dead_letter.id
  message_retention_duration = "604800s"
}

resource "google_pubsub_subscription" "push" {
  name                 = local.sub
  topic                = google_pubsub_topic.budgets.id
  ack_deadline_seconds = 60
  push_config {
    push_endpoint = "${google_cloud_run_v2_service.killswitch.uri}/"
    oidc_token {
      service_account_email = google_service_account.invoker.email
    }
  }
  dead_letter_policy {
    dead_letter_topic     = google_pubsub_topic.dead_letter.id
    max_delivery_attempts = 5
  }
  retry_policy {
    minimum_backoff = "10s"
    maximum_backoff = "600s"
  }
}

resource "google_pubsub_topic_iam_member" "dead_letter_publisher" {
  topic  = google_pubsub_topic.dead_letter.id
  role   = "roles/pubsub.publisher"
  member = local.pubsub_sa
}

resource "google_pubsub_subscription_iam_member" "push_subscriber" {
  subscription = google_pubsub_subscription.push.id
  role         = "roles/pubsub.subscriber"
  member       = local.pubsub_sa
}

# --- The service ---

resource "google_artifact_registry_repository" "images" {
  location               = var.region
  repository_id          = local.repo
  format                 = "DOCKER"
  cleanup_policy_dry_run = false
  # Keep only the last 2 images, so storage stays inside the free 0.5 GB.
  cleanup_policies {
    id     = "keep-last-2"
    action = "KEEP"
    most_recent_versions {
      keep_count = 2
    }
  }
  cleanup_policies {
    id     = "delete-the-rest"
    action = "DELETE"
    condition {
      tag_state = "ANY"
    }
  }
  depends_on = [google_project_service.api]
}

resource "google_cloud_run_v2_service" "killswitch" {
  name                = local.service
  location            = var.region
  deletion_protection = false
  template {
    service_account                  = google_service_account.run.email
    timeout                          = "120s"
    max_instance_request_concurrency = 1
    scaling {
      min_instance_count = 0
      max_instance_count = 1
    }
    containers {
      image = var.image
      resources {
        limits = {
          cpu    = "0.08"
          memory = "128Mi"
        }
        cpu_idle = true # CPU only during requests: in the free tier
      }
      dynamic "env" {
        for_each = local.env
        content {
          name  = env.value.name
          value = env.value.value
        }
      }
    }
  }
  lifecycle {
    precondition {
      condition     = var.image != ""
      error_message = "No image: run setup.sh --build (or, when adopting, --image with the live image)."
    }
    # Set by gcloud's source deploys and the console, not by this configuration.
    # The container's name and startup CPU boost are what gcloud's source deploy chose.
    ignore_changes = [client, client_version, build_config, annotations, labels, template[0].annotations, template[0].labels,
    template[0].containers[0].name, template[0].containers[0].resources[0].startup_cpu_boost]
  }
  depends_on = [google_artifact_registry_repository.images]
}

# Only the invoker may call the service (no allUsers, no allAuthenticatedUsers).
resource "google_cloud_run_v2_service_iam_member" "invoker" {
  name     = google_cloud_run_v2_service.killswitch.name
  location = var.region
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.invoker.email}"
}

resource "google_cloud_scheduler_job" "check" {
  name             = local.job
  region           = var.region
  schedule         = local.schedule
  time_zone        = "Etc/UTC"
  attempt_deadline = "120s"
  retry_config {
    retry_count = 0
  }
  http_target {
    uri         = "${google_cloud_run_v2_service.killswitch.uri}/check"
    http_method = "POST"
    oidc_token {
      service_account_email = google_service_account.invoker.email
      audience              = google_cloud_run_v2_service.killswitch.uri
    }
  }
}

# --- Budgets: emails at the lowest alert percentage (50%), the service acts at 100% ---

data "google_project" "target" {
  for_each   = toset(local.targets)
  project_id = each.key
}

resource "google_billing_budget" "project" {
  provider        = google.budgets
  for_each        = local.amounts
  billing_account = var.billing_account
  display_name    = "${local.prefix}: ${each.key}"
  amount {
    specified_amount {
      currency_code = var.currency
      units         = tostring(floor(each.value))
      nanos         = each.value == floor(each.value) ? null : floor((each.value - floor(each.value)) * 1e9 + 0.5)
    }
  }
  budget_filter {
    projects               = ["projects/${data.google_project.target[each.key].number}"]
    calendar_period        = "MONTH"
    credit_types_treatment = "EXCLUDE_ALL_CREDITS"
  }
  dynamic "threshold_rules" {
    for_each = local.thresholds
    content {
      threshold_percent = threshold_rules.value
      spend_basis       = "CURRENT_SPEND"
    }
  }
  all_updates_rule {
    pubsub_topic   = google_pubsub_topic.budgets.id
    schema_version = "1.0"
  }
  lifecycle {
    precondition {
      condition     = !var.adopt || contains(var.test_projects, each.key) || contains(keys(var.budget_ids), each.key)
      error_message = "Adopting: budget_ids has no ID for ${each.key}; without it a second budget would be created."
    }
  }
}

# The whole billing account: no project filter.
resource "google_billing_budget" "total" {
  provider        = google.budgets
  billing_account = var.billing_account
  display_name    = "${local.prefix} total"
  amount {
    specified_amount {
      currency_code = var.currency
      units         = tostring(floor(var.total_amount))
    }
  }
  budget_filter {
    calendar_period        = "MONTH"
    credit_types_treatment = "EXCLUDE_ALL_CREDITS"
  }
  dynamic "threshold_rules" {
    for_each = local.thresholds
    content {
      threshold_percent = threshold_rules.value
      spend_basis       = "CURRENT_SPEND"
    }
  }
  all_updates_rule {
    pubsub_topic   = google_pubsub_topic.budgets.id
    schema_version = "1.0"
  }
  lifecycle {
    precondition {
      condition     = !var.adopt || contains(keys(var.budget_ids), "total")
      error_message = "Adopting: budget_ids has no \"total\"; without it a second total budget would be created."
    }
  }
}

# --- Alerts (Error Reporting; killswitch/README.md, Alerts). Only with alert_email. ---

resource "google_project_service" "error_reporting" {
  count              = var.alert_email == "" ? 0 : 1
  service            = "clouderrorreporting.googleapis.com"
  disable_on_destroy = false
}

resource "google_monitoring_notification_channel" "email" {
  count        = var.alert_email == "" ? 0 : 1
  display_name = "gcost kill switch alerts"
  type         = "email"
  labels = {
    email_address = var.alert_email
  }
  depends_on = [google_project_service.api]
}
