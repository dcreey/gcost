# Adopting the setup setup.sh's gcloud version created (killswitch/IMPORT.md): with adopt = true
# every live resource is imported, not created. Budget IDs are random, so they come from
# budget_ids. New resources (the alert ones, test projects) are never imported.

locals {
  adopt_one    = var.adopt ? toset(["live"]) : toset([])
  adopt_apis   = var.adopt ? toset(local.apis) : toset([])
  adopt_grants = var.adopt ? { for k, v in local.grants : k => v if contains(var.projects, v.project) } : {}
  adopt_budget = var.adopt ? { for p in var.projects : p => var.budget_ids[p] if contains(keys(var.budget_ids), p) } : {}
  adopt_total  = var.adopt && contains(keys(var.budget_ids), "total") ? toset(["live"]) : toset([])
}

import {
  for_each = var.adopt && var.create_guard ? toset(["live"]) : toset([])
  to       = google_project.guard[0]
  id       = var.guard
}

import {
  for_each = var.adopt && !var.create_guard ? toset(["live"]) : toset([])
  to       = google_billing_project_info.guard[0]
  id       = "projects/${var.guard}"
}

import {
  for_each = local.adopt_apis
  to       = google_project_service.api[each.key]
  id       = "${var.guard}/${each.key}"
}

import {
  for_each = local.adopt_one
  to       = google_service_account.run
  id       = "projects/${var.guard}/serviceAccounts/${local.sa_run}"
}

import {
  for_each = local.adopt_one
  to       = google_service_account.invoker
  id       = "projects/${var.guard}/serviceAccounts/${local.sa_inv}"
}

import {
  for_each = local.adopt_grants
  to       = google_project_iam_member.grant[each.key]
  id       = "${each.value.project} ${each.value.role} serviceAccount:${local.sa_run}"
}

import {
  for_each = local.adopt_one
  to       = google_billing_account_iam_member.viewer
  id       = "${var.billing_account} roles/billing.viewer serviceAccount:${local.sa_run}"
}

import {
  for_each = local.adopt_one
  to       = google_pubsub_topic.budgets
  id       = "projects/${var.guard}/topics/${local.topic}"
}

import {
  for_each = local.adopt_one
  to       = google_pubsub_topic.dead_letter
  id       = "projects/${var.guard}/topics/${local.dlt}"
}

import {
  for_each = local.adopt_one
  to       = google_pubsub_subscription.dead_letter_hold
  id       = "projects/${var.guard}/subscriptions/${local.dlsub}"
}

import {
  for_each = local.adopt_one
  to       = google_pubsub_subscription.push
  id       = "projects/${var.guard}/subscriptions/${local.sub}"
}

import {
  for_each = local.adopt_one
  to       = google_pubsub_topic_iam_member.dead_letter_publisher
  id       = "projects/${var.guard}/topics/${local.dlt} roles/pubsub.publisher ${local.pubsub_sa}"
}

import {
  for_each = local.adopt_one
  to       = google_pubsub_subscription_iam_member.push_subscriber
  id       = "projects/${var.guard}/subscriptions/${local.sub} roles/pubsub.subscriber ${local.pubsub_sa}"
}

import {
  for_each = local.adopt_one
  to       = google_artifact_registry_repository.images
  id       = "projects/${var.guard}/locations/${var.region}/repositories/${local.repo}"
}

import {
  for_each = local.adopt_one
  to       = google_cloud_run_v2_service.killswitch
  id       = "projects/${var.guard}/locations/${var.region}/services/${local.service}"
}

import {
  for_each = local.adopt_one
  to       = google_cloud_run_v2_service_iam_member.invoker
  id       = "projects/${var.guard}/locations/${var.region}/services/${local.service} roles/run.invoker serviceAccount:${local.sa_inv}"
}

import {
  for_each = local.adopt_one
  to       = google_cloud_scheduler_job.check
  id       = "projects/${var.guard}/locations/${var.region}/jobs/${local.job}"
}

import {
  for_each = local.adopt_budget
  to       = google_billing_budget.project[each.key]
  id       = "billingAccounts/${var.billing_account}/budgets/${each.value}"
}

import {
  for_each = local.adopt_total
  to       = google_billing_budget.total
  id       = "billingAccounts/${var.billing_account}/budgets/${var.budget_ids["total"]}"
}
