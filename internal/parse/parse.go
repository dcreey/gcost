// Package parse reads a gcloud storage command line into a Command.
package parse

import (
	"fmt"
	"strings"
)

// Kind says how gcost treats a command.
type Kind string

const (
	Estimated    Kind = "estimated"     // gcost prices it
	Trivial      Kind = "trivial"       // a handful of operations, well under a cent; runs with a note
	NotEstimated Kind = "not-estimated" // gcost can't price it; says so and asks
	NotStorage   Kind = "not-storage"   // not a gcloud storage command at all
)

// Command is a parsed gcloud storage command.
type Command struct {
	Name    string            // cp, mv, rsync, ls, du, rm, cat, restore, "objects update", "buckets update", ...
	Kind    Kind              //
	Flags   map[string]string // long flag name (no dashes) -> value ("true" for booleans)
	Args    []string          // positionals
	Unknown []string          // flags gcost doesn't know (it assumed they take no value)
	Unclear []string          // "--flag word": gcost doesn't know whether --flag takes word as its value
	Global  []string          // gcloud flags before "storage"
	Reason  string            // why it isn't estimated, or what a trivial command does
	Words   []string          // the command as given, from the command name on
}

// Has reports whether a boolean flag is set.
func (c *Command) Has(name string) bool { return c.Flags[name] != "" && c.Flags[name] != "false" }

// Flag returns a flag's value.
func (c *Command) Flag(name string) string { return c.Flags[name] }

// Recursive reports -r/-R/--recursive.
func (c *Command) Recursive() bool { return c.Has("recursive") }

// String rebuilds a readable command line.
func (c *Command) String() string {
	return "gcloud storage " + strings.Join(c.Words, " ")
}

var estimated = map[string]bool{
	"cp": true, "mv": true, "rsync": true, "ls": true, "du": true, "rm": true, "cat": true, "restore": true,
	"objects update": true, "objects list": true, "objects compose": true, "objects rewrite": true,
	"buckets update": true, "buckets list": true, "buckets relocate": true,
}

var trivial = map[string]string{
	"buckets create":                              "creates one bucket (1 Class A operation)",
	"buckets describe":                            "reads one bucket's metadata (1 Class B operation)",
	"buckets delete":                              "deletes an empty bucket (free)",
	"buckets get-iam-policy":                      "1 Class B operation",
	"buckets set-iam-policy":                      "1 Class A operation",
	"buckets add-iam-policy-binding":              "a get and a set (1 Class B, 1 Class A)",
	"buckets remove-iam-policy-binding":           "a get and a set (1 Class B, 1 Class A)",
	"buckets notifications":                       "a few notification operations",
	"objects describe":                            "reads one object's metadata (1 Class B operation)",
	"objects get-iam-policy":                      "1 Class B operation",
	"objects set-iam-policy":                      "1 Class A operation",
	"hmac":                                        "HMAC key management (a few operations)",
	"sign-url":                                    "signs a URL locally (no operations)",
	"service-agent":                               "reads the project's service agent (1 operation)",
	"folders":                                     "folder management (a few operations; listing folders is Class A)",
	"managed-folders":                             "managed folder management (a few operations)",
	"hash":                                        "hashes local files (free; a cloud URL reads metadata, 1 Class B each)",
	"batch-operations jobs list":                  "lists batch operation jobs (metadata only)",
	"batch-operations jobs describe":              "reads one batch operation job's status (metadata only)",
	"batch-operations jobs cancel":                "cancels a running batch operation job (control-plane only)",
	"batch-operations jobs delete":                "deletes a batch operation job record (control-plane only)",
	"batch-operations bucket-operations list":     "lists per-bucket batch operations (metadata only)",
	"batch-operations bucket-operations describe": "reads one per-bucket batch operation's status (metadata only)",
}

var notEstimated = map[string]string{
	"batch-operations":        "runs a managed batch job over many objects; gcost can't count the matching objects or price Storage Intelligence",
	"diagnose":                "uploads and downloads test objects; gcost doesn't price it",
	"insights":                "Storage Insights (inventory reports are billed per object listed)",
	"intelligence-configs":    "Storage Intelligence is billed per bucket and object; gcost doesn't price it",
	"intelligence-findings":   "Storage Intelligence findings",
	"operations":              "long-running operations management",
	"buckets anywhere-caches": "Anywhere Cache is billed per GiB-hour and ingest; gcost doesn't price it",
}

// Long flags that take no value. Every other long flag is assumed to take one.
var boolFlags = map[string]bool{
	"recursive": true, "no-clobber": true, "continue-on-error": true, "daisy-chain": true, "do-not-decompress": true,
	"include-managed-folders": true, "preserve-posix": true, "print-created-message": true, "read-paths-from-stdin": true,
	"skip-unsupported": true, "all-versions": true, "gzip-in-flight-all": true, "gzip-local-all": true,
	"ignore-symlinks": true, "preserve-symlinks": true, "delete-unmatched-destination-objects": true,
	"checksums-only": true, "dry-run": true, "skip-if-dest-has-newer-mtime": true, "buckets": true, "etag": true,
	"exhaustive": true, "fetch-encrypted-object-hashes": true, "readable-sizes": true, "soft-deleted": true,
	"full": true, "json": true, "long": true, "summarize": true, "total": true, "zero-terminator": true,
	"exclude-managed-folders": true, "display-url": true, "async": true, "allow-overwrite": true, "help": true,
	"quiet": true, "log-http": true, "user-output-enabled": true, "event-based-hold": true, "temporary-hold": true,
	"preserve-acl": true, "override-unlocked-retention": true, "enable-autoclass": true, "versioning": true,
	"requester-pays": true, "uniform-bucket-level-access": true, "public-access-prevention": true,
	"default-event-based-hold": true, "lock-retention-period": true, "raw": true,
	"finalize": true, "delete-object": true, "clear-all-object-custom-contexts": true,
}

// Long flags known to take a value. A long flag in neither list is unclear when a plain word
// follows it: it may take the word, or the word may be a path.
var valueFlags = map[string]bool{}

func init() {
	for _, f := range strings.Fields(`storage-class content-type content-encoding content-disposition content-language
		cache-control custom-time custom-metadata update-custom-metadata remove-custom-metadata canned-acl predefined-acl
		acl-file encryption-key decryption-keys exclude manifest-path gzip-in-flight gzip-local additional-headers project
		billing-project account impersonate-service-account configuration format filter verbosity location limit
		page-size sort-by flags-file trace-token if-generation-match if-metageneration-match range exclude-name-pattern
		exclude-name-pattern-file retention-period default-storage-class placement soft-delete-duration
		recovery-point-objective rpo lifecycle-file cors-file labels-file update-labels remove-labels
		web-main-page-suffix web-error-page log-bucket log-object-prefix default-encryption-key retain-until
		retention-mode metadata-file destination source-generation daisy-chain-file storage-class-sync
		destination-kms-key-name operation ttl bucket bucket-list manifest-location included-object-prefixes
		put-metadata rewrite-object put-object-hold update-object-custom-contexts clear-object-custom-contexts
		log-actions log-action-states description target-project insights-dataset-config bucket-filters`) {
		valueFlags[f] = true
	}
}

func isBoolFlag(name string) bool {
	return boolFlags[name] || strings.HasPrefix(name, "clear-") || strings.HasPrefix(name, "no-")
}

// Short flags per command: letter -> long name. A trailing "=" means it takes a value.
var shortFlags = map[string]map[byte]string{
	"cp": {'r': "recursive", 'R': "recursive", 'n': "no-clobber", 'c': "continue-on-error", 'D': "daisy-chain",
		'I': "read-paths-from-stdin", 'L': "manifest-path=", 'P': "preserve-posix", 'U': "skip-unsupported",
		'v': "print-created-message", 's': "storage-class=", 'a': "canned-acl=", 'A': "all-versions",
		'j': "gzip-in-flight=", 'J': "gzip-in-flight-all", 'z': "gzip-local=", 'Z': "gzip-local-all"},
	"rsync": {'r': "recursive", 'R': "recursive", 'd': "delete-unmatched-destination-objects", 'c': "checksums-only",
		'n': "no-clobber", 'x': "exclude=", 'u': "skip-if-dest-has-newer-mtime", 'e': "ignore-symlinks",
		'P': "preserve-posix", 'U': "skip-unsupported", 'a': "canned-acl=", 'j': "gzip-in-flight=",
		'J': "gzip-in-flight-all", 'C': "continue-on-error"},
	"ls": {'r': "recursive", 'R': "recursive", 'l': "long", 'L': "full", 'j': "json", 'b': "buckets",
		'a': "all-versions", 'e': "etag"},
	"du":             {'a': "all-versions", 'c': "total", 's': "summarize", 'e': "exclude-name-pattern=", 'X': "exclude-name-pattern-file=", '0': "zero-terminator", 'r': "readable-sizes"},
	"rm":             {'r': "recursive", 'R': "recursive", 'a': "all-versions", 'c': "continue-on-error", 'I': "read-paths-from-stdin"},
	"cat":            {'r': "range=", 'd': "display-url"},
	"restore":        {'a': "all-versions", 'I': "read-paths-from-stdin"},
	"objects update": {'r': "recursive", 'R': "recursive", 's': "storage-class=", 'a': "all-versions", 'c': "continue-on-error", 'I': "read-paths-from-stdin"},
	"objects list":   {'a': "all-versions", 'e': "exhaustive"},
}

func init() { shortFlags["mv"] = shortFlags["cp"] }

// Parse reads arguments that may start with "gcloud", global gcloud flags, and "storage".
func Parse(argv []string) (*Command, error) {
	c := &Command{Flags: map[string]string{}}
	i := 0
	if i < len(argv) && (argv[i] == "gcloud" || strings.HasSuffix(argv[i], "/gcloud")) {
		i++
	}
	// gcloud flags and release tracks before "storage"
	for i < len(argv) && argv[i] != "storage" {
		a := argv[i]
		switch {
		case a == "alpha" || a == "beta":
			i++
		case strings.HasPrefix(a, "--"):
			c.Global = append(c.Global, a)
			name := strings.TrimPrefix(a, "--")
			if !strings.Contains(name, "=") && !isBoolFlag(name) && i+1 < len(argv) && (valueFlags[name] || !strings.HasPrefix(argv[i+1], "-")) {
				c.Global = append(c.Global, argv[i+1])
				i++
			}
			i++
		case a == "-q":
			c.Global = append(c.Global, a)
			i++
		default:
			if estimated[a] || trivial[a] != "" || notEstimated[a] != "" || a == "objects" || a == "buckets" {
				goto cmd // "gcost cp ..." without "gcloud storage"
			}
			c.Kind = NotStorage
			c.Reason = "not a gcloud storage command"
			c.Args = argv
			return c, nil
		}
	}
	if i < len(argv) && argv[i] == "storage" {
		i++
	}
cmd:
	if i >= len(argv) {
		return nil, fmt.Errorf("no gcloud storage command given")
	}
	c.Words = argv[i:]
	c.Name = argv[i]
	i++
	if (c.Name == "objects" || c.Name == "buckets") && i < len(argv) && !strings.HasPrefix(argv[i], "-") {
		c.Name += " " + argv[i]
		i++
		if c.Name == "buckets notifications" || c.Name == "buckets anywhere-caches" {
			if i < len(argv) && !strings.HasPrefix(argv[i], "-") {
				i++ // sub-subcommand
			}
		}
	} else if c.Name == "batch-operations" && i < len(argv) && !strings.HasPrefix(argv[i], "-") {
		c.Name += " " + argv[i]
		i++
		if i < len(argv) && !strings.HasPrefix(argv[i], "-") {
			c.Name += " " + argv[i]
			i++
		}
	}
	shorts := shortFlags[c.Name]
	for ; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "--":
			c.Args = append(c.Args, argv[i+1:]...)
			i = len(argv)
		case strings.HasPrefix(a, "--"):
			name, val, hasVal := strings.Cut(strings.TrimPrefix(a, "--"), "=")
			switch {
			case hasVal:
				c.Flags[name] = val
			case isBoolFlag(name):
				c.Flags[name] = "true"
			case i+1 < len(argv) && (valueFlags[name] || !strings.HasPrefix(argv[i+1], "-") || argv[i+1] == "-"):
				if !valueFlags[name] {
					c.Unclear = append(c.Unclear, a+" "+argv[i+1])
				}
				c.Flags[name] = argv[i+1]
				i++
			case !valueFlags[name]:
				c.Flags[name] = "true" // an unknown flag never takes a following -flag as its value
				c.Unknown = append(c.Unknown, a)
			default:
				c.Flags[name] = "true"
			}
		case len(a) > 1 && a[0] == '-' && a != "-":
			letters := a[1:]
			for j := 0; j < len(letters); j++ {
				long, ok := shorts[letters[j]]
				if !ok {
					if letters[j] == 'q' {
						c.Flags["quiet"] = "true"
						continue
					}
					c.Unknown = append(c.Unknown, "-"+string(letters[j]))
					continue
				}
				if strings.HasSuffix(long, "=") {
					long = strings.TrimSuffix(long, "=")
					if rest := letters[j+1:]; rest != "" {
						c.Flags[long] = rest
					} else if i+1 < len(argv) {
						c.Flags[long] = argv[i+1]
						i++
					}
					break
				}
				c.Flags[long] = "true"
			}
		default:
			c.Args = append(c.Args, a)
		}
	}
	switch {
	case estimated[c.Name]:
		c.Kind = Estimated
	case trivial[c.Name] != "":
		c.Kind, c.Reason = Trivial, trivial[c.Name]
	case trivial[strings.Fields(c.Name)[0]] != "":
		c.Kind, c.Reason = Trivial, trivial[strings.Fields(c.Name)[0]]
	case notEstimated[c.Name] != "":
		c.Kind, c.Reason = NotEstimated, notEstimated[c.Name]
	case notEstimated[strings.Fields(c.Name)[0]] != "":
		c.Kind, c.Reason = NotEstimated, notEstimated[strings.Fields(c.Name)[0]]
	default:
		c.Kind, c.Reason = NotEstimated, "gcost doesn't know this command"
	}
	if c.Has("help") {
		c.Kind, c.Reason = Trivial, "shows help (no operations)"
	}
	return c, nil
}

// IsCloud reports whether a URL is a Cloud Storage URL.
func IsCloud(u string) bool { return strings.HasPrefix(u, "gs://") }

// IsOtherCloud reports s3:// and other provider URLs gcost doesn't price.
func IsOtherCloud(u string) bool {
	i := strings.Index(u, "://")
	return i > 0 && !IsCloud(u) && !strings.HasPrefix(u, "file://")
}

// SplitURL returns bucket and object name of a gs:// URL.
func SplitURL(u string) (bucket, object string) {
	rest := strings.TrimPrefix(u, "gs://")
	bucket, object, _ = strings.Cut(rest, "/")
	return
}

// HasWildcard reports *, ? or [ in a path or URL.
func HasWildcard(s string) bool { return strings.ContainsAny(s, "*?[") }

// SplitShell splits a shell command line into commands separated by ;, &&, || and |,
// each a list of words with quotes removed. It is enough to find gcloud storage commands
// in what an agent runs; it doesn't expand variables or globs. Redirections (> log, 2>&1, < in)
// are dropped with their targets. A command substitution, $(...) or `...`, stays inside its word
// as written (so the word still shows gcost can't know it), and the commands inside it are
// returned too, before the command that holds them.
func SplitShell(line string) [][]string {
	var out [][]string
	for _, s := range Segments(line) {
		if len(s.Words) > 0 {
			out = append(out, s.Words)
		}
	}
	return out
}

// Segment is one simple command of a shell line and the operator that ends it: ";", "\n",
// "&&", "||", "|", "&", "(" or ")". A command substitution's commands come as their own
// segments between an empty "(" segment and an empty ")" segment, like a subshell.
type Segment struct {
	Words []string
	End   string
	Sub   bool // inside a command substitution
}

// Commands returns the line's simple commands outside command substitutions: what the line
// itself runs, for callers that want exactly one.
func Commands(line string) [][]string {
	var out [][]string
	for _, s := range Segments(line) {
		if len(s.Words) > 0 && !s.Sub {
			out = append(out, s.Words)
		}
	}
	return out
}

// reserved are the words that open or continue a compound command; a substitution in the
// command after them runs inside it (in the loop, in the branch).
var reserved = map[string]bool{"do": true, "then": true, "else": true, "elif": true, "if": true, "{": true, "!": true}

// Segments splits a shell line into simple commands, keeping the operators between them.
func Segments(line string) []Segment {
	var segs []Segment
	var words, inner []string
	var cur strings.Builder
	inWord, skip := false, false
	flushWord := func() {
		if inWord {
			if skip {
				skip = false // a redirection's target
			} else {
				words = append(words, cur.String())
			}
			cur.Reset()
			inWord = false
		}
	}
	flushCmd := func(end string) {
		flushWord()
		skip = false
		if len(inner) > 0 {
			// `do X=$(gcloud ...)`: the loop opens before the substitution runs.
			k := 0
			for k < len(words) && reserved[words[k]] {
				k++
			}
			if k > 0 {
				segs = append(segs, Segment{Words: words[:k], End: ""})
				words = words[k:]
			}
		}
		for _, in := range inner {
			segs = append(segs, Segment{End: "(", Sub: true})
			for _, s := range Segments(in) {
				s.Sub = true
				segs = append(segs, s)
			}
			segs = append(segs, Segment{End: ")", Sub: true})
		}
		inner = nil
		segs = append(segs, Segment{Words: words, End: end})
		words = nil
	}
	// subst copies a $(...), ${...} or `...` starting at i into the word as written, notes the
	// commands inside, and returns the index of its last byte.
	subst := func(i int) int {
		start := i
		switch {
		case line[i] == '`':
			j := i + 1
			for ; j < len(line) && line[j] != '`'; j++ {
				if line[j] == '\\' {
					j++
				}
			}
			end := min(j, len(line)-1)
			inner = append(inner, line[i+1:min(j, len(line))])
			cur.WriteString(line[start : end+1])
			return end
		case strings.HasPrefix(line[i:], "${"):
			j := strings.IndexByte(line[i:], '}')
			if j < 0 {
				j = len(line) - i - 1
			}
			cur.WriteString(line[i : i+j+1])
			return i + j
		}
		// $( ... ): find the matching parenthesis, skipping quotes.
		depth := 0
		j := i + 1
		for ; j < len(line); j++ {
			switch line[j] {
			case '\\':
				j++
			case '\'':
				if k := strings.IndexByte(line[j+1:], '\''); k >= 0 {
					j += k + 1
				}
			case '(':
				depth++
			case ')':
				depth--
			}
			if depth == 0 {
				break
			}
		}
		end := min(j, len(line)-1)
		body := line[i+2 : max(min(j, len(line)), i+2)]
		inner = append(inner, strings.TrimSuffix(strings.TrimPrefix(body, "("), ")")) // $((...)) is arithmetic; scanning it is harmless
		cur.WriteString(line[start : end+1])
		return end
	}
	isSubst := func(i int) bool {
		return line[i] == '`' || line[i] == '$' && i+1 < len(line) && (line[i+1] == '(' || line[i+1] == '{')
	}
	for i := 0; i < len(line); i++ {
		ch := line[i]
		switch {
		case ch == '\'':
			j := strings.IndexByte(line[i+1:], '\'')
			if j < 0 {
				j = len(line) - i - 1
			}
			cur.WriteString(line[i+1 : i+1+j])
			inWord = true
			i += j + 1
		case ch == '"':
			inWord = true
			for i++; i < len(line) && line[i] != '"'; i++ {
				switch {
				case line[i] == '\\' && i+1 < len(line):
					i++
					cur.WriteByte(line[i])
				case isSubst(i):
					i = subst(i)
				default:
					cur.WriteByte(line[i])
				}
			}
		case ch == '\\' && i+1 < len(line):
			i++
			if line[i] != '\n' {
				cur.WriteByte(line[i])
				inWord = true
			}
		case isSubst(i):
			i = subst(i)
			inWord = true
		case ch == '#' && !inWord:
			// A comment, to the end of the line (an apostrophe in it opens no quote).
			if j := strings.IndexByte(line[i:], '\n'); j >= 0 {
				i += j - 1
			} else {
				i = len(line)
			}
		case ch == '>' || ch == '<' || ch == '&' && i+1 < len(line) && line[i+1] == '>':
			// A redirection: drop a file-descriptor number written just before it, the operator
			// (>, >>, >|, >&, <, <<, <<<, <&, <>, &>, &>>) and its target.
			if inWord && isDigits(cur.String()) {
				cur.Reset()
				inWord = false
			}
			flushWord()
			for i+1 < len(line) && strings.IndexByte("<>|&", line[i+1]) >= 0 {
				if line[i+1] == '&' && line[i] == '&' || line[i+1] == '|' && line[i] != '>' {
					break
				}
				i++
			}
			skip = true
		case ch == ';' || ch == '\n' || ch == '(' || ch == ')':
			flushCmd(string(ch))
		case ch == '|' || ch == '&':
			end := string(ch)
			if i+1 < len(line) && (line[i+1] == ch || ch == '|' && line[i+1] == '&') {
				end += string(line[i+1])
				i++
			}
			flushCmd(end)
		case ch == ' ' || ch == '\t':
			flushWord()
		default:
			cur.WriteByte(ch)
			inWord = true
		}
	}
	flushCmd(";")
	var out []Segment
	for _, s := range segs {
		if len(s.Words) > 0 || s.End != ";" && s.End != "\n" && s.End != "" {
			out = append(out, s)
		}
	}
	return out
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// FindStorageCommands returns the gcloud storage commands in a shell line (after any leading
// VAR=value assignments, sudo, env, time or command), including those inside loops (see Scan).
func FindStorageCommands(line string) [][]string {
	var out [][]string
	for _, f := range Scan(line) {
		if f.Tool == "gcloud" && isStorage(f.Words) {
			out = append(out, f.Words)
		}
	}
	return out
}

// HasStorageWord reports whether argv (without "gcloud") names the storage group before
// the first positional word, skipping gcloud flags and their values.
func HasStorageWord(argv []string) bool {
	for j := 0; j < len(argv); j++ {
		x := argv[j]
		if x == "storage" {
			return true
		}
		if strings.HasPrefix(x, "--") && !strings.Contains(x, "=") && !isBoolFlag(strings.TrimPrefix(x, "--")) {
			j++
			continue
		}
		if !strings.HasPrefix(x, "-") && x != "alpha" && x != "beta" {
			return false
		}
	}
	return false
}
