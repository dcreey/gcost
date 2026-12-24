package main

import (
	"strings"
	"testing"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/catalog"
	"github.com/dcreey/gcost/internal/pricing"
)

const sample = `---
about:
  copyright: |2
    text: here
storage:
  bucket:
    archiv:
      cost:
        us-central1:
          month: 0.0012
    standard-multi:
      cost:
        us-multi:
          month: 0.026
  retrieval:
    archiv:
      cost:
        us-central1:
          month: 9
`

func TestParseAndCompare(t *testing.T) {
	got, err := ParseStorage(strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	if got["archiv"]["us-central1"] != 0.0012 || got["standard-multi"]["us-multi"] != 0.026 || len(got) != 2 {
		t.Fatalf("%v", got)
	}
	cf, _ := catalog.Parse(data.Prices)
	_, checked := Compare(pricing.New(cf), got)
	if checked != 2 {
		t.Errorf("checked %d", checked)
	}
	diffs, _ := Compare(pricing.New(cf), map[string]map[string]float64{"archiv": {"us-central1": 0.5}})
	if len(diffs) != 1 {
		t.Errorf("a wrong price must be reported: %v", diffs)
	}
}
