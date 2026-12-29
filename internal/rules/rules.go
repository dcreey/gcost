// Package rules reads data/ops.yaml (JSON syntax, which is valid YAML).
package rules

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Method is one JSON API method and its operation class.
type Method struct {
	Class  string `json:"class"` // A, B or free
	Source string `json:"source"`
	Note   string `json:"note"`
}

// Rule is one cited pricing rule.
type Rule struct {
	ID      string `json:"id"`
	Text    string `json:"text"`
	Source  string `json:"source"`
	Checked string `json:"checked"`
}

// GcloudDefaults are gcloud's transfer settings that change the operation count.
type GcloudDefaults struct {
	ResumableThreshold                    int64 `json:"resumableThreshold"`
	ParallelCompositeThreshold            int64 `json:"parallelCompositeThreshold"`
	ParallelCompositeComponentSize        int64 `json:"parallelCompositeComponentSize"`
	MaxComposeComponents                  int64 `json:"maxComposeComponents"`
	SlicedDownloadThresholdMultiFile      int64 `json:"slicedDownloadThresholdMultiFile"`
	SlicedDownloadThresholdSingleFile     int64 `json:"slicedDownloadThresholdSingleFile"`
	SlicedDownloadComponentSize           int64 `json:"slicedDownloadComponentSize"`
	SlicedDownloadMaxComponentsMultiFile  int64 `json:"slicedDownloadMaxComponentsMultiFile"`
	SlicedDownloadMaxComponentsSingleFile int64 `json:"slicedDownloadMaxComponentsSingleFile"`
	MaxRetries                            int64 `json:"maxRetries"`
}

// Ops is the whole file.
type Ops struct {
	Checked                string            `json:"checked"`
	Sources                map[string]string `json:"sources"`
	Methods                map[string]Method `json:"methods"`
	Gcloud                 GcloudDefaults    `json:"gcloud"`
	ListPageSize           int64             `json:"listPageSize"`
	MinimumDays            map[string]int    `json:"minimumDays"`
	SoftDeleteDefaultDays  int               `json:"softDeleteDefaultDays"`
	BucketRelocationPerGiB float64           `json:"bucketRelocationPerGiB"`
	WorstCase              struct {
		RetryFraction float64 `json:"retryFraction"`
	} `json:"worstCase"`
	Rules []Rule `json:"rules"`
}

// Parse reads and checks ops.yaml.
func Parse(b []byte) (*Ops, error) {
	var o Ops
	if err := json.Unmarshal(b, &o); err != nil {
		return nil, fmt.Errorf("ops.yaml: %w", err)
	}
	if o.ListPageSize <= 0 || o.Gcloud.ResumableThreshold <= 0 || len(o.Methods) == 0 {
		return nil, fmt.Errorf("ops.yaml: missing listPageSize, gcloud defaults or methods")
	}
	for name, m := range o.Methods {
		if m.Class != "A" && m.Class != "B" && m.Class != "free" {
			return nil, fmt.Errorf("ops.yaml: method %s has class %q", name, m.Class)
		}
		if _, ok := o.Sources[m.Source]; !ok {
			return nil, fmt.Errorf("ops.yaml: method %s cites unknown source %q", name, m.Source)
		}
	}
	for _, r := range o.Rules {
		if _, ok := o.Sources[r.Source]; !ok || r.Checked == "" {
			return nil, fmt.Errorf("ops.yaml: rule %s needs a known source and a checked date", r.ID)
		}
	}
	return &o, nil
}

// Class returns a method's operation class.
func (o *Ops) Class(method string) string {
	if m, ok := o.Methods[method]; ok {
		return m.Class
	}
	return ""
}

// Cite returns "rule text (URL, checked DATE)" for a rule id.
func (o *Ops) Cite(id string) string {
	for _, r := range o.Rules {
		if r.ID == id {
			return fmt.Sprintf("%s (%s, checked %s)", r.Text, o.Sources[r.Source], r.Checked)
		}
	}
	return ""
}

// URL returns the source URL for a rule id.
func (o *Ops) URL(id string) string {
	for _, r := range o.Rules {
		if r.ID == id {
			return o.Sources[r.Source]
		}
	}
	return ""
}

// MinDays returns the minimum storage duration of a class.
func (o *Ops) MinDays(class string) int {
	return o.MinimumDays[strings.ToUpper(class)]
}
