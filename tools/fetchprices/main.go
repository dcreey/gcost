// Command fetchprices regenerates data/prices.json from the Cloud Billing Catalog API.
// The Catalog API is free to call. It needs a Google login: a gcloud access token
// (`gcloud auth print-access-token`, also free) or GCOST_TOKEN (set by the weekly workflow).
//
//	go run ./tools/fetchprices [-o data/prices.json]
//	go run ./tools/fetchprices -rates [-o data/rates.json]   (BigQuery and resource prices: internal/rates)
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/dcreey/gcost/internal/catalog"
	"github.com/dcreey/gcost/internal/rates"
)

func main() {
	out := flag.String("o", "", "output file (default data/prices.json, or data/rates.json with -rates)")
	rt := flag.Bool("rates", false, "rebuild data/rates.json instead")
	qp := flag.String("quota-project", "", "Google Cloud project for X-Goog-User-Project quota header (defaults to GCOST_QUOTA_PROJECT)")
	flag.Parse()
	if *qp != "" {
		os.Setenv("GCOST_QUOTA_PROJECT", *qp)
	}
	tok := os.Getenv("GCOST_TOKEN")
	if tok == "" {
		var err error
		if tok, err = catalog.Token(); err != nil {
			fmt.Fprintln(os.Stderr, "fetchprices:", err)
			os.Exit(1)
		}
	}
	if *rt {
		if *out == "" {
			*out = "data/rates.json"
		}
		os.Exit(fetchRates(*out, tok))
	}
	if *out == "" {
		*out = "data/prices.json"
	}
	f, err := catalog.FetchAPI(&http.Client{Timeout: 60 * time.Second}, "", tok)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fetchprices:", err)
		os.Exit(1)
	}
	// Keep the old effective times of SKUs whose price did not change, and write nothing
	// if no price changed, so the weekly pull request shows only real changes.
	if old, err := os.ReadFile(*out); err == nil {
		if prev, err := catalog.Parse(old); err == nil {
			if !catalog.CarryForward(prev, f) {
				fmt.Printf("%s: no price changes (%d SKUs)\n", *out, len(f.SKUs))
				return
			}
		}
	}
	if err := catalog.WriteFile(*out, f); err != nil {
		fmt.Fprintln(os.Stderr, "fetchprices:", err)
		os.Exit(1)
	}
	fmt.Printf("wrote %s: %d SKUs, fetched %s\n", *out, len(f.SKUs), f.Fetched)
}

// fetchRates rebuilds data/rates.json from every service internal/rates needs. A key no SKU
// matches is left out (gcost then asks about commands that need it) and listed.
func fetchRates(out, tok string) int {
	client := &http.Client{Timeout: 60 * time.Second}
	n, missing, err := fetchRatesFrom(client, "", out, tok, rates.Services)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fetchprices:", err)
		return 1
	}
	fmt.Printf("%s: %d rates; no SKU matched (left out, gcost asks): %v\n", out, n, missing)
	return 0
}

// fetchRatesFrom fetches the given services from base ("" for the live Cloud Billing Catalog API),
// merges with any existing table at out (preserving page-verified keys with no matched SKU), and
// writes the result atomically to out.
func fetchRatesFrom(client *http.Client, base, out, tok string, services map[string]string) (int, []string, error) {
	files := map[string]*catalog.File{}
	for name, id := range services {
		f, err := catalog.FetchService(client, base, tok, id, 1)
		if err != nil {
			return 0, nil, fmt.Errorf("%s: %w", name, err)
		}
		files[name] = f
	}
	t, missing := rates.FromCatalog(files)
	if old, err := os.ReadFile(out); err == nil {
		if prev, err := rates.Parse(old); err == nil {
			t.Add(rates.Keep(prev, missing))
		}
	}
	b, err := json.MarshalIndent(t, "", " ")
	if err != nil {
		return 0, nil, err
	}
	tmp := out + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return 0, nil, err
	}
	if err := os.Rename(tmp, out); err != nil {
		return 0, nil, err
	}
	return len(t.Rates), missing, nil
}
