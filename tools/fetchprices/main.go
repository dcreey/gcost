// Command fetchprices regenerates data/prices.json from the Cloud Billing Catalog API.
// The Catalog API is free to call. It needs a Google login: a gcloud access token
// (`gcloud auth print-access-token`, also free) or GCOST_TOKEN (set by the weekly workflow).
//
//	go run ./tools/fetchprices [-o data/prices.json]
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/dcreey/gcost/internal/catalog"
)

func main() {
	out := flag.String("o", "data/prices.json", "output file")
	flag.Parse()
	tok := os.Getenv("GCOST_TOKEN")
	if tok == "" {
		var err error
		if tok, err = catalog.Token(); err != nil {
			fmt.Fprintln(os.Stderr, "fetchprices:", err)
			os.Exit(1)
		}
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
