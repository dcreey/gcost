terraform {
  # Pinned: setup.sh checks the installed OpenTofu is this version (killswitch/README.md, Setup).
  required_version = "= 1.13.1"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "= 8.12.0"
    }
  }
  # State stays on the owner's machine, outside the repo: setup.sh passes the path at init.
  backend "local" {}
}
