// Package wrapper is what the Claude Code hooks know of gcost's PATH wrapper: two sh scripts
// named gcloud and gsutil in $GCOST_HOME/wrapper/bin (gcost before, the real tool, gcost after).
//
// `gcost hook --session-start` puts the folder first on PATH for Claude's Bash commands only,
// through CLAUDE_ENV_FILE. The same line marks the session each time Claude's shell runs it, so
// the PreToolUse hook leaves gcloud calls to the wrapper only once the wrapper is really on PATH.
package wrapper

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/dcreey/gcost/internal/ledger"
	"github.com/dcreey/gcost/internal/realbin"
)

func home(parts ...string) (string, error) {
	d, err := ledger.Dir()
	return filepath.Join(append([]string{d, "wrapper"}, parts...)...), err
}

// Dir is the wrapper's folder: $GCOST_HOME/wrapper/bin.
func Dir() (string, error) { return home("bin") }

// Intact reports whether the folder holds both scripts.
func Intact(dir string) bool {
	return realbin.IsShim(filepath.Join(dir, "gcloud")) && realbin.IsShim(filepath.Join(dir, "gsutil"))
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// PathLine is the shell code Claude Code runs before each Bash command: dir first on PATH, then
// the session's marker, only if gcloud and gsutil really are the scripts (no alias, function or
// earlier folder in the way); otherwise the marker is removed and the hook prices as before.
func PathLine(dir, marker string) string {
	d, m := quote(dir), quote(marker)
	have, want := `$(command -v gcloud):$(command -v gsutil)`, filepath.Join(dir, "gcloud")+":"+filepath.Join(dir, "gsutil")
	if realbin.IsShim(filepath.Join(dir, "bq")) { // bq's script is made only where bq is installed
		have, want = have+`:$(command -v bq)`, want+":"+filepath.Join(dir, "bq")
	}
	return fmt.Sprintf(`case "$PATH" in %s:*) ;; *) export PATH=%s":$PATH" ;; esac; if [ "%s" = %s ]; then { : > %s; } 2>/dev/null; else rm -f %s 2>/dev/null; fi`, d, d, have, quote(want), m, m)
}

var unsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func marker(session string) (string, error) {
	return home("sessions", unsafe.ReplaceAllString(session, "_"))
}

// StartSession makes the sessions folder, removes markers older than 30 days, and returns this
// session's marker path. The marker itself is made by PathLine, in Claude's shell.
func StartSession(session string, now time.Time) (string, error) {
	if session == "" {
		return "", fmt.Errorf("no session id")
	}
	m, err := marker(session)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(m), 0o700); err != nil {
		return "", err
	}
	old, _ := os.ReadDir(filepath.Dir(m))
	for _, o := range old {
		if fi, err := o.Info(); err == nil && now.Sub(fi.ModTime()) > 30*24*time.Hour {
			_ = os.Remove(filepath.Join(filepath.Dir(m), o.Name()))
		}
	}
	return m, nil
}

// Active reports whether this session's gcloud calls go through the wrapper: Claude's shell has
// run the PATH line, and the scripts are still there.
func Active(session string) bool {
	m, err := marker(session)
	if session == "" || err != nil {
		return false
	}
	if _, err := os.Stat(m); err != nil {
		return false
	}
	dir, err := Dir()
	return err == nil && Intact(dir)
}
