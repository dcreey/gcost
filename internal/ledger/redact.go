package ledger

import (
	"regexp"
	"strings"
)

var (
	// A flag or variable whose name says it holds a secret (or a path to one): its value is replaced.
	secretName = regexp.MustCompile(`(?i)(token|secret|passw|apikey|api[-_]key|credential|private[-_]key|auth|signature|key[-_]?file|hmac)`)
	// Values that look like secrets whatever they're called, anywhere in the line.
	secretValue = []*regexp.Regexp{
		regexp.MustCompile(`ya29\.[\w.-]+`),                     // Google OAuth access tokens
		regexp.MustCompile(`AIza[\w-]{30,}`),                    // Google API keys
		regexp.MustCompile(`GOOG[\w]{20,}`),                     // HMAC access ids
		regexp.MustCompile(`eyJ[\w-]+\.[\w-]+\.[\w-]+`),         // JWTs
		regexp.MustCompile(`(?i)bearer\s+[\w.~+/=-]+`),          // Authorization headers
		regexp.MustCompile(`-----BEGIN[^-]*PRIVATE KEY-----.*`), // pasted keys
	}
	// A whole word (or a VAR=value's value) that is one long random-looking string. Paths, gs://
	// URLs and file names (they have a / or an extension) are left alone, so `gcost spend` can
	// still name buckets and objects.
	longToken   = regexp.MustCompile(`^[A-Za-z0-9+_-]{32,}={0,2}$`)
	hasDigit    = regexp.MustCompile(`[0-9]`)
	hasLetter   = regexp.MustCompile(`[A-Za-z]`)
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
		case looksLikeToken(w):
			words[i] = hidden
		case hasEq && looksLikeToken(val):
			words[i] = name + "=" + hidden
		}
	}
	out := strings.Join(words, " ")
	out = queryString.ReplaceAllString(out, "$1?"+hidden)
	for _, re := range secretValue {
		out = re.ReplaceAllString(out, hidden)
	}
	return out
}

func looksLikeToken(w string) bool {
	return longToken.MatchString(w) && hasDigit.MatchString(w) && hasLetter.MatchString(w)
}
