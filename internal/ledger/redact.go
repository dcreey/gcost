package ledger

import (
	"regexp"
	"strings"
)

var (
	// A flag or variable whose name says it holds a secret: --access-token-file is fine to keep
	// (a path), but its value and those of the others are replaced.
	secretName = regexp.MustCompile(`(?i)(token|secret|passw|apikey|api[-_]key|credential|private[-_]key|auth|signature|key[-_]?file|hmac)`)
	// Values that look like secrets whatever they're called.
	secretValue = []*regexp.Regexp{
		regexp.MustCompile(`ya29\.[\w.-]+`),                     // Google OAuth access tokens
		regexp.MustCompile(`AIza[\w-]{30,}`),                    // Google API keys
		regexp.MustCompile(`GOOG[\w]{20,}`),                     // HMAC access ids
		regexp.MustCompile(`(?i)bearer\s+[\w.~+/=-]+`),          // Authorization headers
		regexp.MustCompile(`-----BEGIN[^-]*PRIVATE KEY-----.*`), // pasted keys
		regexp.MustCompile(`\b[A-Za-z0-9+/_-]{32,}={0,2}`),      // long random-looking strings
	}
	queryString = regexp.MustCompile(`(\w+://[^\s?#]*)\?[^\s#]*`)
)

const hidden = "[REDACTED]"

// Redact removes what looks like a token or key, and query strings, from a command line before
// it's written to the ledger. Bucket and object names stay: they're what `gcost spend` reports.
func Redact(cmd string) string {
	words := strings.Fields(cmd)
	for i := 0; i < len(words); i++ {
		w := words[i]
		name, val, hasEq := strings.Cut(w, "=")
		switch {
		case hasEq && secretName.MatchString(strings.TrimLeft(name, "-")) && val != "":
			words[i] = name + "=" + hidden
		case strings.HasPrefix(w, "-") && !hasEq && secretName.MatchString(w) && i+1 < len(words) && !strings.HasPrefix(words[i+1], "-"):
			words[i+1] = hidden
			i++
		}
	}
	out := strings.Join(words, " ")
	out = queryString.ReplaceAllString(out, "$1?"+hidden)
	for _, re := range secretValue {
		out = re.ReplaceAllStringFunc(out, func(m string) string {
			if strings.HasPrefix(m, "gs://") || strings.Contains(m, "/") && !strings.ContainsAny(m, "+=") && looksLikePath(m) {
				return m
			}
			return hidden
		})
	}
	return out
}

// looksLikePath keeps long object paths (photos/2026/12/IMG_0001.jpg) out of the long-string rule:
// a path has several short segments, a token doesn't.
func looksLikePath(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		if len(p) >= 32 {
			return false
		}
	}
	return true
}
