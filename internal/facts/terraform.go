package facts

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/dcreey/gcost/internal/pricing"
)

var (
	tfResource = regexp.MustCompile(`resource\s+"google_storage_bucket"\s+"[^"]*"\s*\{`)
	tfAttr     = regexp.MustCompile(`(?m)^\s*(name|location|storage_class)\s*=\s*"([^"]*)"`)
)

// TerraformBucket looks for `resource "google_storage_bucket"` with a literal name equal to
// name in .tf files under dir (up to 4 levels, skipping .terraform). Only literal strings count.
func TerraformBucket(dir, name string) *Bucket {
	var found *Bucket
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || found != nil {
			return nil
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			if d.Name() == ".terraform" || d.Name() == ".git" || d.Name() == "node_modules" || strings.Count(rel, string(filepath.Separator)) >= 4 {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".tf") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		found = parseTerraform(string(b), name, path)
		return nil
	})
	return found
}

func parseTerraform(src, name, path string) *Bucket {
	for _, loc := range tfResource.FindAllStringIndex(src, -1) {
		body := block(src[loc[1]:])
		attrs := map[string]string{}
		for _, m := range tfAttr.FindAllStringSubmatch(body, -1) {
			if _, seen := attrs[m[1]]; !seen {
				attrs[m[1]] = m[2]
			}
		}
		if attrs["name"] != name {
			continue
		}
		b := &Bucket{Name: name, SoftDeleteDays: -1, Objects: -1, Bytes: -1, SoftDeleted: -1,
			Source: "Terraform (" + filepath.Base(path) + ")"}
		if attrs["storage_class"] != "" {
			b.Class, b.ClassKnown = pricing.NormalizeClass(attrs["storage_class"]), true
		} else {
			// Terraform's default storage_class is STANDARD.
			b.Class, b.ClassKnown = "STANDARD", true
		}
		if attrs["location"] != "" {
			b.Location, b.LocationKnown = pricing.ParseLocation(attrs["location"], ""), true
		}
		return b
	}
	return nil
}

// block returns the text up to the brace that closes the one just opened.
func block(s string) string {
	depth := 1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[:i]
			}
		}
	}
	return s
}
