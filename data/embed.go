// Package data embeds the price file and the operation rules into the gcost binary.
package data

import _ "embed"

// Prices is prices.json: Cloud Storage SKUs from the Cloud Billing Catalog API.
//
//go:embed prices.json
var Prices []byte

// Ops is ops.yaml: how gcloud storage commands map to billed operations, with sources.
//
//go:embed ops.yaml
var Ops []byte

// Rates is rates.json: prices for BigQuery and billed resources (see internal/rates).
//
//go:embed rates.json
var Rates []byte
