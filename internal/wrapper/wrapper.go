// Package wrapper manages gcost's PATH wrapper: a folder of links named gcloud and gsutil that
// point at the gcost binary. With the folder first on PATH, every gcloud or gsutil call reaches
// gcost at the moment it runs, with its real arguments and working directory; gcost prices it,
// checks the budget, places a hold, runs the real tool and records how it ended.
//
// For Claude Code, `gcost hook --session-start` (a SessionStart hook) puts the folder first on
// PATH for Claude's Bash commands only, through CLAUDE_ENV_FILE, and leaves a marker so the
// PreToolUse hook knows this session's gcloud calls go through the wrapper and doesn't count
// them a second time.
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

// Tools are the names the wrapper answers to.
var Tools = []string{"gcloud", "gsutil"}

// Dir is the wrapper's folder: $GCOST_HOME/wrapper/bin.
func Dir() (string, error) {
	d, err := ledger.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "wrapper", "bin"), nil
}

func sessionsDir() (string, error) {
	d, err := ledger.Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "wrapper", "sessions"), nil
}

// Intact reports whether the folder holds both links, and both lead to gcost.
func Intact(dir string) bool {
	for _, t := range Tools {
		if !realbin.IsGcost(filepath.Join(dir, t)) {
			return false
		}
	}
	return true
}

// Install makes the folder and links gcloud and gsutil in it to exe (the gcost binary). It
// replaces links of its own, and refuses to replace anything else.
func Install(exe string) (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	for _, t := range Tools {
		p := filepath.Join(dir, t)
		if _, err := os.Lstat(p); err == nil {
			if !realbin.IsGcost(p) {
				if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeSymlink == 0 {
					return "", fmt.Errorf("%s exists and isn't gcost's link; remove it first", p)
				}
			}
			if err := os.Remove(p); err != nil {
				return "", err
			}
		}
		if err := os.Symlink(exe, p); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// Uninstall removes the links (only ones leading to gcost), the folder if it's then empty, and
// the session markers.
func Uninstall() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	for _, t := range Tools {
		p := filepath.Join(dir, t)
		if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(p); err != nil {
				return "", err
			}
		}
	}
	_ = os.Remove(dir)
	if s, err := sessionsDir(); err == nil {
		_ = os.RemoveAll(s)
	}
	return dir, nil
}

// PathLine is the shell code that puts dir first on PATH, once.
func PathLine(dir string) string {
	q := "'" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
	return fmt.Sprintf(`case ":$PATH:" in *:%s:*) ;; *) export PATH=%s":$PATH" ;; esac`, q, q)
}

var unsafe = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func marker(session string) (string, error) {
	s, err := sessionsDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(s, unsafe.ReplaceAllString(session, "_")), nil
}

// StartSession records that this Claude Code session's shell runs gcloud through the wrapper.
// It removes markers older than 30 days.
func StartSession(session string, now time.Time) error {
	if session == "" {
		return fmt.Errorf("no session id")
	}
	m, err := marker(session)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m), 0o700); err != nil {
		return err
	}
	if old, err := os.ReadDir(filepath.Dir(m)); err == nil {
		for _, o := range old {
			if fi, err := o.Info(); err == nil && now.Sub(fi.ModTime()) > 30*24*time.Hour {
				_ = os.Remove(filepath.Join(filepath.Dir(m), o.Name()))
			}
		}
	}
	return os.WriteFile(m, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// Active reports whether this session's gcloud calls go through the wrapper: its SessionStart
// hook put the folder on PATH, and the links are still gcost's.
func Active(session string) bool {
	if session == "" {
		return false
	}
	m, err := marker(session)
	if err != nil {
		return false
	}
	if _, err := os.Stat(m); err != nil {
		return false
	}
	dir, err := Dir()
	return err == nil && Intact(dir)
}

// Sessions counts the session markers.
func Sessions() int {
	s, err := sessionsDir()
	if err != nil {
		return 0
	}
	es, _ := os.ReadDir(s)
	return len(es)
}
