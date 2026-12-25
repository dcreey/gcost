// Package realbin finds the real gcloud or gsutil, skipping gcost's PATH wrapper, so gcost never
// runs itself in their place.
//
// The wrapper is two small sh scripts named gcloud and gsutil (gcost before, the real tool, gcost
// after), first on PATH. Every place gcost runs gcloud itself (its lookups, its token, the person's
// command under `gcost cp`) goes through Find, so it never goes through a script.
package realbin

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Marker is in every wrapper script, and only there.
const Marker = "gcost before"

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

// Find returns the real gcloud or gsutil: the override variable if set, otherwise the first one
// on PATH that isn't a wrapper script. The answer is cached for the process.
func Find(name string) (string, error) {
	ov := os.Getenv(Override(name))
	key := name + "\x00" + os.Getenv("PATH") + "\x00" + ov
	mu.Lock()
	defer mu.Unlock()
	if p, ok := cache[key]; ok {
		return p, nil
	}
	if ov != "" {
		if IsShim(ov) {
			return "", ErrSelf
		}
		cache[key] = ov
		return ov, nil
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		for _, n := range names(name) {
			p := filepath.Join(dir, n)
			st, err := os.Stat(p)
			if dir == "" || err != nil || st.IsDir() || runtime.GOOS != "windows" && st.Mode()&0o111 == 0 || IsShim(p) {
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

// IsShim reports whether path is a gcost wrapper script: its first bytes hold Marker.
func IsShim(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, 512)
	n, _ := f.Read(b)
	return bytes.Contains(b[:n], []byte(Marker))
}
