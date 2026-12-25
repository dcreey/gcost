package main

import "errors"

var errNoExec = errors.New("no exec")

// execve: Windows has no exec; the caller runs the tool as a child instead.
func execve(string, []string) error { return errNoExec }
