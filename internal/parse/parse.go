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
	"buckets update": true, "buckets list": true,
}

var trivial = map[string]string{
	"buckets create":                    "creates one bucket (1 Class A operation)",
	"buckets describe":                  "reads one bucket's metadata (1 Class B operation)",
	"buckets delete":                    "deletes an empty bucket (free)",
	"buckets get-iam-policy":            "1 Class B operation",
	"buckets set-iam-policy":            "1 Class A operation",
	"buckets add-iam-policy-binding":    "a get and a set (1 Class B, 1 Class A)",
	"buckets remove-iam-policy-binding": "a get and a set (1 Class B, 1 Class A)",
	"buckets notifications":             "a few notification operations",
	"objects describe":                  "reads one object's metadata (1 Class B operation)",
	"objects get-iam-policy":            "1 Class B operation",
	"objects set-iam-policy":            "1 Class A operation",
	"hmac":                              "HMAC key management (a few operations)",
	"sign-url":                          "signs a URL locally (no operations)",
	"service-agent":                     "reads the project's service agent (1 operation)",
	"folders":                           "folder management (a few operations; listing folders is Class A)",
	"managed-folders":                   "managed folder management (a few operations)",
	"hash":                              "hashes local files (free; a cloud URL reads metadata, 1 Class B each)",
}

var notEstimated = map[string]string{
	"buckets relocate":        "moves every object in the bucket to a new location; can cost a lot and gcost doesn't price it yet",
	"batch-operations":        "runs a job over many objects; gcost doesn't price batch jobs",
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
			if !strings.Contains(name, "=") && !isBoolFlag(name) && i+1 < len(argv) {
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
			case i+1 < len(argv):
				c.Flags[name] = argv[i+1]
				i++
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
// in what an agent runs; it doesn't expand variables or globs.
func SplitShell(line string) [][]string {
	var cmds [][]string
	var words []string
	var cur strings.Builder
	inWord := false
	flushWord := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	flushCmd := func() {
		flushWord()
		if len(words) > 0 {
			cmds = append(cmds, words)
		}
		words = nil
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
				if line[i] == '\\' && i+1 < len(line) {
					i++
				}
				cur.WriteByte(line[i])
			}
		case ch == '\\' && i+1 < len(line):
			i++
			if line[i] != '\n' {
				cur.WriteByte(line[i])
				inWord = true
			}
		case ch == ';' || ch == '\n' || ch == '|' || ch == '&' || ch == '(' || ch == ')':
			flushCmd()
		case ch == ' ' || ch == '\t':
			flushWord()
		default:
			cur.WriteByte(ch)
			inWord = true
		}
	}
	flushCmd()
	return cmds
}

// FindStorageCommands returns the gcloud storage commands in a shell line
// (after any leading VAR=value assignments, sudo, env, time or command).
func FindStorageCommands(line string) [][]string {
	var out [][]string
	for _, w := range SplitShell(line) {
		for len(w) > 0 && (strings.Contains(w[0], "=") && !strings.HasPrefix(w[0], "-") ||
			w[0] == "sudo" || w[0] == "env" || w[0] == "time" || w[0] == "command" || w[0] == "exec") {
			w = w[1:]
		}
		if len(w) < 2 || !(w[0] == "gcloud" || strings.HasSuffix(w[0], "/gcloud")) {
			continue
		}
		for j := 1; j < len(w); j++ {
			x := w[j]
			if x == "storage" {
				out = append(out, w)
				break
			}
			if strings.HasPrefix(x, "--") && !strings.Contains(x, "=") && !isBoolFlag(strings.TrimPrefix(x, "--")) {
				j++ // the flag's value
				continue
			}
			if !strings.HasPrefix(x, "-") && x != "alpha" && x != "beta" {
				break
			}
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
