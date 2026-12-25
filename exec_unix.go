//go:build !windows

package main

import (
	"errors"
	"os"
	"syscall"
)

var errNoExec = errors.New("no exec")

// execve replaces gcost with path: same process, terminal, signals and exit code. It returns only
// on failure.
func execve(path string, args []string) error {
	return syscall.Exec(path, append([]string{path}, args...), os.Environ())
}
