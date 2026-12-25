# Inputs: the owner's ~/.config/gcost/killswitch.tfvars (never in the repo), plus the
# settings setup.sh keeps in ~/.config/gcost/killswitch/wrapper.tfvars.json (mode, image,
# test projects).

variable "billing_account" {
  description = "The billing account ID (XXXXXX-XXXXXX-XXXXXX). Never commit it."
  type        = string
}

variable "guard" {
  description = "The project the service runs in. It is never switched off."
  type        = string
}

variable "create_guard" {
  description = "Create the guard project (else it must exist)."
  type        = bool
  default     = false
}

variable "projects" {
  description = "The projects the service may switch off (same order as the service's PROJECTS list)."
  type        = list(string)
  validation {
    condition     = length(var.projects) > 0
    error_message = "List at least one project."
  }
  validation {
    condition     = !contains(var.projects, var.guard)
    error_message = "The guard project can't be one of the projects it switches off."
  }
}

variable "project_amount" {
  description = "Each project's monthly budget."
  type        = number
  default     = 10
}

variable "total_amount" {
  description = "The billing account's monthly budget."
  type        = number
  default     = 25
}

variable "currency" {
  description = "The billing account's currency."
  type        = string
  default     = "USD"
}

variable "region" {
  description = "Where the service, its image repository and the scheduler job live."
  type        = string
  default     = "us-central1"
}

variable "check_interval" {
  description = "How often the usage check runs: minutes dividing 60 (15m) or hours (1h)."
  type        = string
  default     = "15m"
  validation {
    condition     = can(regex("^([1-9][0-9]?m|[1-9][0-9]?h)$", var.check_interval))
    error_message = "Use minutes or hours, e.g. 15m or 1h."
  }
}

variable "alert_percents" {
  description = "The usage check alerts (Error Reporting) when a month-to-date estimate first crosses these percentages of its budget; at 100% it switches off. Budgets email billing admins at the lowest one."
  type        = list(number)
  default     = [50]
  validation {
    condition     = alltrue([for p in var.alert_percents : p > 0 && p < 100])
    error_message = "Percentages are between 0 and 100 (100% switches off)."
  }
}

variable "max_buckets" {
  description = "Storage buckets per project priced at their own class and location (the busiest by requests); the rest at the dearest class. It bounds the work and the log detail, not the Monitoring series read."
  type        = number
  default     = 25
  validation {
    condition     = var.max_buckets >= 1 && floor(var.max_buckets) == var.max_buckets
    error_message = "max_buckets is a whole number, at least 1."
  }
}

variable "mode" {
  description = "dry-run (only logs and alerts) or armed (unlinks billing). setup.sh --arm / --disarm."
  type        = string
  default     = "dry-run"
  validation {
    condition     = contains(["dry-run", "armed"], var.mode)
    error_message = "mode is dry-run or armed."
  }
}

variable "image" {
  description = "The service's image, built by setup.sh --build (Tofu never builds)."
  type        = string
  default     = ""
}

variable "test_projects" {
  description = "Throwaway projects added by setup.sh --test: a $0.01 budget each, on the service's list."
  type        = list(string)
  default     = []
  validation {
    condition     = !contains(var.test_projects, var.guard)
    error_message = "The guard project can't be a test project."
  }
  validation {
    condition     = length(setintersection(var.test_projects, var.projects)) == 0
    error_message = "A test project must be a throwaway project, not one of the real ones."
  }
}

variable "alert_email" {
  description = "Where Error Reporting emails alerts; empty leaves the alert resources out."
  type        = string
  default     = ""
}

variable "adopt" {
  description = "Import the resources setup.sh's gcloud version created (killswitch/IMPORT.md). While adopting, the service's settings and the budgets' thresholds stay exactly as they are live, so the plan shows no changes; the next plain apply brings the new ones."
  type        = bool
  default     = false
}

variable "budget_ids" {
  description = "When adopting: the live budgets' IDs, by project ID, plus \"total\"."
  type        = map(string)
  default     = {}
}
