// Command crosscheck compares data/prices.json's storage prices with the daily pricing file of
// google-cloud-pricing-cost-calculator (Apache-2.0, see NOTICE), an independent reading of the same
// Catalog API. It prints differences and exits 1 if any storage price differs by more than 1%.
// The file is downloaded for comparison only, never stored or shipped.
//
//	go run ./tools/crosscheck [-file pricing.yml]
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/catalog"
	"github.com/dcreey/gcost/internal/pricing"
)

const url = "https://raw.githubusercontent.com/Cyclenerd/google-cloud-pricing-cost-calculator/master/pricing.yml"

func main() {
	file := flag.String("file", "", "read pricing.yml from this file instead of downloading it")
	flag.Parse()
	var r io.Reader
	if *file != "" {
		f, err := os.Open(*file)
		if err != nil {
			fail(err)
		}
		defer f.Close()
		r = f
	} else {
		resp, err := (&http.Client{Timeout: 120 * time.Second}).Get(url)
		if err != nil {
			fail(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			fail(fmt.Errorf("%s: HTTP %d", url, resp.StatusCode))
		}
		r = resp.Body
	}
	theirs, err := ParseStorage(r)
	if err != nil {
		fail(err)
	}
	cf, err := catalog.Parse(data.Prices)
	if err != nil {
		fail(err)
	}
	diffs, checked := Compare(pricing.New(cf), theirs)
	fmt.Printf("Compared %d storage prices with google-cloud-pricing-cost-calculator.\n", checked)
	for _, d := range diffs {
		fmt.Println("  " + d)
	}
	if len(diffs) > 0 {
		os.Exit(1)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "crosscheck:", err)
	os.Exit(2)
}

// ParseStorage reads storage.bucket.<class>.cost.<region>.month from the YAML file
// (a tiny indentation reader: enough for this file's plain mappings).
func ParseStorage(r io.Reader) (map[string]map[string]float64, error) {
	out := map[string]map[string]float64{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var path []string
	var indents []int
	for sc.Scan() {
		line := sc.Text()
		trim := strings.TrimLeft(line, " ")
		if trim == "" || strings.HasPrefix(trim, "#") || trim == "---" {
			continue
		}
		ind := len(line) - len(trim)
		for len(indents) > 0 && indents[len(indents)-1] >= ind {
			indents, path = indents[:len(indents)-1], path[:len(path)-1]
		}
		key, val, ok := strings.Cut(trim, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		if val == "" || val == "|" || val == "|2" {
			indents, path = append(indents, ind), append(path, key)
			continue
		}
		// storage bucket <class> cost <region> month
		if len(path) == 5 && path[0] == "storage" && path[1] == "bucket" && path[3] == "cost" && key == "month" {
			f, err := strconv.ParseFloat(val, 64)
			if err != nil {
				continue
			}
			if out[path[2]] == nil {
				out[path[2]] = map[string]float64{}
			}
			out[path[2]][path[4]] = f
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no storage prices found in the file")
	}
	return out, sc.Err()
}

// Compare checks each of their (class, region) prices against gcost's lookup.
func Compare(p *pricing.Prices, theirs map[string]map[string]float64) (diffs []string, checked int) {
	classes := map[string]string{"standard": "STANDARD", "nearline": "NEARLINE", "coldline": "COLDLINE", "archiv": "ARCHIVE"}
	for key, regions := range theirs {
		base, kind, _ := strings.Cut(key, "-")
		class, ok := classes[base]
		if !ok {
			continue
		}
		for region, want := range regions {
			loc := pricing.Location{Name: region, Type: "region"}
			switch kind {
			case "dual":
				loc.Type = "dual-region"
			case "multi":
				loc = pricing.ParseLocation(strings.TrimSuffix(region, "-multi"), "multi-region")
			}
			r, err := p.Storage(loc, class)
			if err != nil {
				diffs = append(diffs, fmt.Sprintf("%s %s: they have $%g, gcost has no SKU (%v)", key, region, want, err))
				continue
			}
			checked++
			got := r.Price
			if want > 0 && math.Abs(got-want)/want > 0.01 {
				diffs = append(diffs, fmt.Sprintf("%s %s: they have $%g per GiB-month, gcost $%g (%s)", key, region, want, got, r.SKU))
			}
		}
	}
	sort.Strings(diffs)
	return diffs, checked
}
