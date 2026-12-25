// Package realbin finds the real gcloud or gsutil on PATH, skipping gcost's own wrapper, so
// gcost never runs itself in their place.
//
// gcost's wrapper (gcost wrapper install) is a folder of links named gcloud and gsutil that point
// at the gcost binary. Put first on PATH, every `gcloud` an agent runs reaches gcost, which prices
// it and then runs the real one. Every place gcost runs gcloud (its lookups, its own token, the
// person's command) goes through Find, so it never loops back into the wrapper.
package realbin

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Override is the environment variable that names the real binary: GCOST_GCLOUD or GCOST_GSUTIL.
func Override(name string) string { return "GCOST_" + strings.ToUpper(name) }

// ErrNotFound: no real binary on PATH (only gcost's wrapper, or nothing).
var ErrNotFound = errors.New("not found")

// ErrSelf: the override names gcost's own wrapper.
var ErrSelf = errors.New("is gcost's own wrapper, not the real one")

var (
	mu    sync.Mutex
	cache = map[string]string{} // "name\x00PATH\x00override" -> path
)

// Find returns the real gcloud or gsutil: the override variable (GCOST_GCLOUD, GCOST_GSUTIL) if
// set, otherwise the first one on PATH that isn't gcost. A candidate is gcost when it is the
// running executable, or a link whose target is named gcost (the wrapper of another gcost
// install). The answer is cached for the process.
func Find(name string) (string, error) {
	ov := os.Getenv(Override(name))
	key := name + "\x00" + os.Getenv("PATH") + "\x00" + ov
	mu.Lock()
	defer mu.Unlock()
	if p, ok := cache[key]; ok {
		return p, nil
	}
	if ov != "" {
		if IsGcost(ov) {
			return "", ErrSelf
		}
		cache[key] = ov
		return ov, nil
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			dir = "."
		}
		for _, n := range names(name) {
			p := filepath.Join(dir, n)
			st, err := os.Stat(p)
			if err != nil || st.IsDir() || runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
				continue
			}
			if IsGcost(p) {
				continue
			}
			cache[key] = p
			return p, nil
		}
	}
	return "", ErrNotFound
}

func names(name string) []string {
	if runtime.GOOS == "windows" {
		return []string{name + ".exe", name + ".cmd", name + ".bat"}
	}
	return []string{name}
}

// IsGcost reports whether path is gcost itself: the running executable, or a link (at any
// depth) to a file named gcost.
func IsGcost(path string) bool {
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	if self, err := os.Executable(); err == nil {
		if ss, err := os.Stat(self); err == nil && os.SameFile(st, ss) {
			return true
		}
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		b := strings.TrimSuffix(filepath.Base(real), ".exe")
		return b == "gcost"
	}
	return false
}
