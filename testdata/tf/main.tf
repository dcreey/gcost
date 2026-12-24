resource "google_storage_bucket" "photos" {
  name          = "lab-photos"
  location      = "US-CENTRAL1"
  storage_class = "ARCHIVE"
  soft_delete_policy {
    retention_duration_seconds = 0
  }
}

resource "google_storage_bucket" "site" {
  name     = "lab-site"
  location = "US"
}
