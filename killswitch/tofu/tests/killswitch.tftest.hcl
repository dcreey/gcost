# Offline: every provider is a mock, so nothing reaches Google. setup_test.go runs it when tofu
# and the pinned provider are available; CI always does.

mock_provider "google" {
  mock_data "google_project" {
    defaults = { number = "123456789" }
  }
  mock_resource "google_cloud_run_v2_service" {
    defaults = { uri = "https://killswitch-abc-uc.a.run.app" }
  }
  mock_resource "google_service_account" {
    defaults = { email = "killswitch-run@guard-p.iam.gserviceaccount.com" }
  }
}

mock_provider "google" {
  alias = "budgets"
}

variables {
  billing_account = "000000-000000-000000"
  guard           = "guard-p"
  projects        = ["p1", "p2"]
  image           = "us-central1-docker.pkg.dev/guard-p/cloud-run-source-deploy/killswitch:test"
}

run "fresh_setup" {
  command = plan

  assert {
    condition     = google_cloud_run_v2_service.killswitch.template[0].scaling[0].max_instance_count == 1
    error_message = "at most 1 instance"
  }
  assert {
    condition     = google_cloud_run_v2_service.killswitch.template[0].containers[0].resources[0].cpu_idle == true
    error_message = "CPU must be allocated only during requests"
  }
  assert {
    condition     = one([for e in google_cloud_run_v2_service.killswitch.template[0].containers[0].env : e.value if e.name == "PROJECTS"]) == "p1,p2"
    error_message = "PROJECTS is the listed projects, never the guard"
  }
  assert {
    condition     = one([for e in google_cloud_run_v2_service.killswitch.template[0].containers[0].env : e.value if e.name == "KILL_MODE"]) == "dry-run"
    error_message = "dry-run by default"
  }
  assert {
    condition     = one([for e in google_cloud_run_v2_service.killswitch.template[0].containers[0].env : e.value if e.name == "ALERT_PERCENTS"]) == "50" && one([for e in google_cloud_run_v2_service.killswitch.template[0].containers[0].env : e.value if e.name == "TOTAL_BUDGET"]) == "25"
    error_message = "alert at 50% by default; the total budget"
  }
  assert {
    condition     = one([for e in google_cloud_run_v2_service.killswitch.template[0].containers[0].env : e.value if e.name == "MAX_BUCKETS"]) == "25"
    error_message = "25 buckets priced by their own class by default"
  }
  assert {
    condition     = [for r in google_billing_budget.project["p1"].threshold_rules : r.threshold_percent] == [0.5, 1.0] && [for r in google_billing_budget.total.threshold_rules : r.threshold_percent] == [0.5, 1.0]
    error_message = "budgets: email at 50%, act at 100% (no 90%)"
  }
  assert {
    condition     = alltrue([for b in google_billing_budget.project : b.budget_filter[0].credit_types_treatment == "EXCLUDE_ALL_CREDITS"]) && google_billing_budget.total.budget_filter[0].credit_types_treatment == "EXCLUDE_ALL_CREDITS"
    error_message = "every budget counts cost before credits"
  }
  assert {
    condition     = tolist(google_billing_budget.project["p1"].budget_filter[0].projects) == tolist(["projects/123456789"]) && google_billing_budget.project["p1"].amount[0].specified_amount[0].units == "10"
    error_message = "project budget: by project number, $10"
  }
  assert {
    condition     = length(google_project_iam_member.grant) == 6 && !contains([for g in google_project_iam_member.grant : g.project], "guard-p")
    error_message = "3 roles on each listed project, none on the guard"
  }
  assert {
    condition     = google_cloud_scheduler_job.check.schedule == "*/15 * * * *" && google_cloud_scheduler_job.check.retry_config[0].retry_count == 0
    error_message = "every 15 minutes, no retries"
  }
  assert {
    condition     = length(google_monitoring_notification_channel.email) == 0 && length(google_project_service.error_reporting) == 0
    error_message = "no alert resources without alert_email"
  }
}

run "armed_with_test_project_and_alerts" {
  command = plan
  variables {
    mode           = "armed"
    test_projects  = ["throwaway"]
    alert_email    = "owner@example.com"
    check_interval = "1h"
    alert_percents = [75, 40]
  }
  assert {
    condition     = one([for e in google_cloud_run_v2_service.killswitch.template[0].containers[0].env : e.value if e.name == "KILL_MODE"]) == "armed"
    error_message = "armed"
  }
  assert {
    condition     = one([for e in google_cloud_run_v2_service.killswitch.template[0].containers[0].env : e.value if e.name == "PROJECTS"]) == "p1,p2,throwaway"
    error_message = "the test project is on the list"
  }
  assert {
    condition     = google_billing_budget.project["throwaway"].amount[0].specified_amount[0].units == "0" && google_billing_budget.project["throwaway"].amount[0].specified_amount[0].nanos == 10000000
    error_message = "the test project's budget is $0.01"
  }
  assert {
    condition     = one([for e in google_cloud_run_v2_service.killswitch.template[0].containers[0].env : e.value if e.name == "ALERT_PERCENTS"]) == "75,40" && [for r in google_billing_budget.total.threshold_rules : r.threshold_percent] == [0.4, 1.0]
    error_message = "configured percentages; budgets email at the lowest"
  }
  assert {
    condition     = google_cloud_scheduler_job.check.schedule == "0 */1 * * *"
    error_message = "hourly schedule"
  }
  assert {
    condition     = length(google_monitoring_notification_channel.email) == 1 && google_monitoring_notification_channel.email[0].labels.email_address == "owner@example.com"
    error_message = "the email channel"
  }
}

run "created_guard_keeps_its_billing" {
  command = plan
  variables {
    create_guard = true
  }
  assert {
    condition     = google_project.guard[0].billing_account == "000000-000000-000000" && length(google_billing_project_info.guard) == 0 && google_project.guard[0].deletion_policy == "ABANDON"
    error_message = "a created guard is linked by google_project itself and abandoned on destroy"
  }
}

run "percent_of_100_refused" {
  command = plan
  variables {
    alert_percents = [50, 100]
  }
  expect_failures = [var.alert_percents]
}

run "guard_is_never_a_target" {
  command = plan
  variables {
    projects = ["p1", "guard-p"]
  }
  expect_failures = [var.projects]
}

run "test_project_must_be_throwaway" {
  command = plan
  variables {
    test_projects = ["p1"]
  }
  expect_failures = [var.test_projects]
}

run "no_image_no_service" {
  command = plan
  variables {
    image = ""
  }
  expect_failures = [google_cloud_run_v2_service.killswitch]
}

# Adopting (import blocks) can't run here: tofu test doesn't support importing. setup_test.go
# checks the import blocks and the budget-ID preconditions statically; killswitch/IMPORT.md's
# first plan checks them for real.
