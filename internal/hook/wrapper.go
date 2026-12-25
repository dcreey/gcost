package hook

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dcreey/gcost/internal/parse"
	"github.com/dcreey/gcost/internal/realbin"
	"github.com/dcreey/gcost/internal/wrapper"
)

// SessionStart is the SessionStart hook (gcost hook --session-start). When the wrapper's scripts
// are there, it appends one line to CLAUDE_ENV_FILE (Claude Code runs that file before each Bash
// command) that puts their folder first on PATH and marks the session, so the PreToolUse hook
// leaves its gcloud calls to the wrapper. It prints nothing and always exits 0.
func SessionStart(stdin io.Reader, stdout, stderr io.Writer) int {
	var in struct {
		SessionID string `json:"session_id"`
	}
	_ = json.NewDecoder(stdin).Decode(&in)
	dir, err := wrapper.Dir()
	if err != nil || !wrapper.Intact(dir) {
		return 0 // not installed: the PreToolUse hook works as before
	}
	env := os.Getenv("CLAUDE_ENV_FILE")
	if env == "" {
		fmt.Fprintln(stderr, "gcost hook --session-start: CLAUDE_ENV_FILE isn't set, so the wrapper isn't on PATH for this session")
		return 0
	}
	m, err := wrapper.StartSession(in.SessionID, Now())
	if err != nil {
		fmt.Fprintln(stderr, "gcost hook --session-start:", err)
		return 0
	}
	f, err := os.OpenFile(env, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = fmt.Fprintln(f, wrapper.PathLine(dir, m))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "gcost hook --session-start:", err)
		return 0
	}
	return 0
}

// mentions is a cheap first look: a line with none of these can't touch gcloud, gcost or PATH.
var mentions = []string{"gcloud", "gsutil", "bq", "gcost", "GCOST", "PATH", "googleapis", "google-cloud-sdk", "google.cloud", "approve"}

func mightMatter(line string) bool {
	for _, m := range mentions {
		if strings.Contains(line, m) {
			return true
		}
	}
	return false
}

// guardAsks are asked about whether or not the wrapper is on: steps only the person may take.
func guardAsks(line string) []string {
	var asks []string
	lower := strings.ToLower(line)
	if strings.Contains(lower, "gcost") && strings.Contains(lower, "approve") {
		asks = append(asks, "this runs `gcost approve`. Only the person approves a gcost request, in their own terminal; an agent must not.")
	}
	for _, s := range parse.Segments(line) {
		if w := s.Words; len(w) > 1 && filepath.Base(w[0]) == "gcost" && (w[1] == "before" || w[1] == "after") {
			asks = append(asks, "this runs `gcost "+w[1]+"` by hand. Only the wrapper's scripts run it; by hand it can settle a hold as if a command had ended, or hold one that never runs.")
			break
		}
	}
	if strings.Contains(line, "ledger.jsonl") || strings.Contains(line, "wrapper/sessions") {
		asks = append(asks, "this touches gcost's ledger or its records. Only the person may change them.")
	}
	for _, s := range parse.Segments(line) {
		for i, w := range s.Words {
			name, _, isAssign := strings.Cut(w, "=")
			switch {
			case isAssign && strings.HasPrefix(name, "GCOST_") && !strings.HasPrefix(w, "-"):
			case (i > 0 && (s.Words[0] == "export" || s.Words[0] == "unset" || s.Words[0] == "declare" || s.Words[0] == "typeset" || s.Words[0] == "env")) && strings.HasPrefix(name, "GCOST_"):
			case i > 0 && s.Words[0] == "env" && (w == "-u" || w == "--unset") && i+1 < len(s.Words) && strings.HasPrefix(s.Words[i+1], "GCOST_"):
			default:
				continue
			}
			asks = append(asks, "this changes gcost's own settings ("+name+"). Only the person may change them.")
			return asks
		}
	}
	return asks
}

// bypasses lists the ways a line gets past the wrapper, and which of the found commands the hook
// must still price itself (the wrapper won't see them). A change to PATH or the environment for
// the line, sudo or `command -p` may hide every gcloud call in it, so then all are priced here.
// It can't see inside scripts or programs the line runs.
func bypasses(line string, found []parse.Found, dir string) (asks []string, priced []parse.Found) {
	add := func(s string) {
		for _, a := range asks {
			if a == s {
				return
			}
		}
		asks = append(asks, s)
	}
	all := false
	isTool := func(w string) bool {
		b := filepath.Base(w)
		return b == "gcloud" || b == "gsutil" || b == "bq"
	}
	full := map[string]bool{}
	for _, s := range parse.Segments(line) {
		w := s.Words
		if len(w) == 0 {
			continue
		}
		hasTool := false
		for _, x := range w {
			if isTool(x) {
				hasTool = true
				if strings.Contains(x, "/") && filepath.Dir(x) != dir {
					full[x] = true
					add(fmt.Sprintf("this runs %s by its full path, which skips gcost's wrapper.", x))
				}
			}
		}
		for i, x := range w {
			name, _, isAssign := strings.Cut(x, "=")
			switch {
			case isAssign && (name == "PATH" || name == "path") && !strings.HasPrefix(x, "-"):
				all = true
				add("this changes PATH, so its gcloud may not be gcost's wrapper.")
			case i > 0 && (name == "PATH" || name == "path") && (w[0] == "export" || w[0] == "unset" || w[0] == "declare" || w[0] == "typeset" || w[0] == "readonly" || w[0] == "local"):
				all = true
				add("this changes PATH, so its gcloud may not be gcost's wrapper.")
			case x == "env" && i+1 < len(w) && (w[i+1] == "-i" || w[i+1] == "-" || w[i+1] == "--ignore-environment" || w[i+1] == "-u" || w[i+1] == "-P"):
				all = true
				add("this runs a command with a changed environment (env " + w[i+1] + "), which can skip gcost's wrapper.")
			case x == "command" && i+1 < len(w) && strings.HasPrefix(w[i+1], "-") && strings.Contains(w[i+1], "p"):
				all = true
				add("this uses `command -p`, which looks commands up on the system's default PATH, past gcost's wrapper.")
			case (x == "sudo" || x == "doas" || x == "su") && hasTool:
				all = true
				add("this runs gcloud as another user (" + x + "), whose PATH skips gcost's wrapper.")
			case filepath.Base(w[0]) == "gcost" && (x == "--yes" || x == "-y" || x == "--max-cost" || strings.HasPrefix(x, "--max-cost=")):
				all = true
				add("this runs gcost with " + x + ", which lets it run commands the person hasn't seen.")
			case w[0] == "hash" && x == "-p":
				all = true
				add("this points the shell's command cache (hash -p) somewhere else.")
			case w[0] == "alias" && i > 0 && (strings.HasPrefix(x, "gcloud=") || strings.HasPrefix(x, "gsutil=") || strings.HasPrefix(x, "bq=")):
				all = true
				add("this redefines gcloud, gsutil or bq with an alias.")
			case (w[0] == "function" && i == 1 && isTool(x)) || (i == 0 && isTool(x) && len(w) == 1 && s.End == "("):
				all = true
				add("this defines a shell function named " + x + ", in place of gcost's wrapper.")
			}
		}
	}
	if strings.Contains(line, dir) || strings.Contains(line, "gcost/wrapper") {
		add("this touches gcost's wrapper folder. Only the person may change it.")
	}
	for _, s := range []string{"google-cloud-sdk/", "gcloud.py", "gsutil.py", "bootstrapping/"} {
		if strings.Contains(line, s) {
			all = true
			add("this runs the Cloud SDK's own files directly, past gcost's wrapper.")
			break
		}
	}
	if strings.Contains(line, "storage.googleapis.com") || strings.Contains(line, "storage.cloud.google.com") || strings.Contains(line, "bigquery.googleapis.com") || strings.Contains(line, "google.cloud") {
		add("this calls Google Cloud without gcloud or bq (the API or a client library), which gcost can't price or see.")
	}
	if all {
		return asks, found
	}
	for _, f := range found {
		// By full path, or a tool the wrapper has no script for (bq when it wasn't installed).
		if len(f.Words) > 0 && (full[f.Words[0]] || !realbin.IsShim(filepath.Join(dir, f.Tool))) {
			priced = append(priced, f)
		}
	}
	return asks, priced
}
