package rates

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The docs state how many prices and regions data/rates.json has. This keeps them from drifting.
func TestDocsMatchRates(t *testing.T) {
	tb, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	region := regexp.MustCompile(`^[a-z]+-[a-z]+\d+$`) // a Google Cloud region, not a multi-region
	all, vms := map[string]bool{}, map[string]bool{}
	for _, r := range tb.Rates {
		if region.MatchString(r.Region) && !strings.HasPrefix(r.Region, "aws-") && !strings.HasPrefix(r.Region, "azure-") {
			all[r.Region] = true
			if r.Key == "gce.e2.core" {
				vms[r.Region] = true
			}
		}
	}
	n := len(tb.Rates)
	count := fmt.Sprintf("%d,%03d", n/1000, n%1000)
	if n < 1000 {
		count = fmt.Sprint(n)
	}
	want := map[string][]string{
		"README.md":        {count + " list prices across " + fmt.Sprint(len(all)) + " Google Cloud regions (VMs in " + fmt.Sprint(len(vms)) + " of them)"},
		"docs/commands.md": {count + " on-demand list prices", fmt.Sprint(len(all)) + " Google Cloud regions", "VMs are priced in " + fmt.Sprint(len(vms)) + " regions"},
		"llms.txt":         {count + " list prices across " + fmt.Sprint(len(all)) + " Google Cloud regions (VMs in " + fmt.Sprint(len(vms)) + ")"},
	}
	for file, phrases := range want {
		b, err := os.ReadFile(filepath.Join("..", "..", file))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(b)), " ")
		for _, p := range phrases {
			if !strings.Contains(text, p) {
				t.Errorf("%s doesn't say %q (data/rates.json)", file, p)
			}
		}
	}
}
