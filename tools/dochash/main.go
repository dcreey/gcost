// Command dochash checks whether the pages data/ops.yaml cites have changed since they were
// last read. It fetches each source, keeps the visible text of its main content, and compares
// a SHA-256 with data/doc-hashes.json. A change means a person should re-read the page and
// re-check the rules that cite it (the monthly workflow opens an issue).
//
//	go run ./tools/dochash           report changes, exit 1 if any
//	go run ./tools/dochash -update   record the current hashes
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/dcreey/gcost/data"
	"github.com/dcreey/gcost/internal/rules"
)

const hashFile = "data/doc-hashes.json"

var (
	reDrop  = regexp.MustCompile(`(?is)<(script|style|noscript|svg|nav|header|footer)[^>]*>.*?</(script|style|noscript|svg|nav|header|footer)>`)
	reMain  = regexp.MustCompile(`(?is)<(main|article)[^>]*>(.*)</(main|article)>`)
	reTag   = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpace = regexp.MustCompile(`\s+`)
	// Lines that change on every visit, not with the content.
	reNoise = regexp.MustCompile(`(?i)last updated [0-9a-z ,-]+ utc\.?`)
)

// Text keeps the visible text of a page's main content, whitespace collapsed.
func Text(html string) string {
	html = reDrop.ReplaceAllString(html, " ")
	if m := reMain.FindStringSubmatch(html); m != nil {
		html = m[2]
	}
	t := reTag.ReplaceAllString(html, " ")
	t = reNoise.ReplaceAllString(t, " ")
	return strings.TrimSpace(reSpace.ReplaceAllString(t, " "))
}

// Hash is the SHA-256 of Text.
func Hash(html string) string {
	s := sha256.Sum256([]byte(Text(html)))
	return hex.EncodeToString(s[:])
}

func main() {
	update := flag.Bool("update", false, "record current hashes")
	flag.Parse()
	o, err := rules.Parse(data.Ops)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	old := map[string]string{}
	if b, err := os.ReadFile(hashFile); err == nil {
		_ = json.Unmarshal(b, &old)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	now := map[string]string{}
	var changed, failed []string
	keys := make([]string, 0, len(o.Sources))
	for k := range o.Sources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		u := o.Sources[k]
		resp, err := client.Get(u)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%s): %v", k, u, err))
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if rerr != nil {
			failed = append(failed, fmt.Sprintf("%s (%s): %v", k, u, rerr))
			continue
		}
		if resp.StatusCode != 200 {
			failed = append(failed, fmt.Sprintf("%s (%s): HTTP %d", k, u, resp.StatusCode))
			continue
		}
		now[u] = Hash(string(body))
		if old[u] != "" && old[u] != now[u] {
			changed = append(changed, fmt.Sprintf("%s: %s", k, u))
		}
	}
	if *update {
		b, _ := json.MarshalIndent(now, "", " ")
		if err := os.WriteFile(hashFile, append(b, '\n'), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Printf("recorded %d hashes in %s\n", len(now), hashFile)
	}
	for _, c := range changed {
		fmt.Println("CHANGED " + c)
	}
	for _, f := range failed {
		fmt.Println("FAILED  " + f)
	}
	if !*update && (len(changed) > 0 || len(failed) > 0) {
		os.Exit(1)
	}
}
