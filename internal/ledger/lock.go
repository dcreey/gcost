package ledger

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"time"
)

// Lock timing. A lock is held only while gcost reads the ledger and appends a line or two, so
// waiting a few seconds is plenty; a lock file older than staleAfter was left by a crash.
var (
	lockWait   = 5 * time.Second
	staleAfter = 30 * time.Second
)

// lock takes an exclusive lock by creating path with O_EXCL. This works the same on every system
// gcost is built for (Windows has no flock in the standard library), and needs no dependency.
func lock(path string) (func(), error) {
	deadline := time.Now().Add(lockWait)
	delay := 2 * time.Millisecond
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(strconv.Itoa(os.Getpid()))
			f.Close()
			return func() { os.Remove(path) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if st, serr := os.Stat(path); serr == nil && time.Since(st.ModTime()) > staleAfter {
			os.Remove(path) // left behind by a process that died holding it
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("gcost's ledger is locked (%s); if no gcost is running, delete that file", path)
		}
		time.Sleep(delay)
		if delay < 50*time.Millisecond {
			delay *= 2
		}
	}
}
