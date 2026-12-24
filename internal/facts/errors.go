package facts

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Kinds of failed lookups. gcost never stops on one: it falls back and says what it lost.
const (
	Denied      = "permission-denied"
	NoGcloud    = "gcloud-missing"
	NotSignedIn = "not-signed-in"
	NotFound    = "not-found"
	APIOff      = "api-disabled"
	NoData      = "no-data"
	Skipped     = "skipped"
	Other       = "failed"
)

// LookupError is a lookup that failed, with the IAM permission it needed when that was the cause.
type LookupError struct {
	Kind       string
	Permission string
	Msg        string
}

func (e *LookupError) Error() string { return e.Kind + ": " + e.Msg }

// Kind returns the kind of a lookup error ("" for nil).
func Kind(err error) string {
	var le *LookupError
	if errors.As(err, &le) {
		return le.Kind
	}
	if err != nil {
		return Other
	}
	return ""
}

// Classify turns a gcloud failure into a LookupError. perm is the permission the call needs.
func Classify(err error, perm string) error {
	if err == nil {
		return nil
	}
	var le *LookupError
	if errors.As(err, &le) {
		return le
	}
	msg := err.Error()
	low := strings.ToLower(msg)
	switch {
	case errors.Is(err, exec.ErrNotFound) || strings.Contains(low, "executable file not found"):
		return &LookupError{Kind: NoGcloud, Msg: "gcloud is not installed or not on PATH"}
	case strings.Contains(low, "do not currently have an active account") || strings.Contains(low, "reauthentication") ||
		strings.Contains(low, "gcloud auth login") || strings.Contains(low, "401") || strings.Contains(low, "invalid_grant"):
		return &LookupError{Kind: NotSignedIn, Msg: "gcloud is not signed in (run gcloud auth login)"}
	case strings.Contains(low, "403") || strings.Contains(low, "permission_denied") || strings.Contains(low, "does not have") ||
		strings.Contains(low, "permission denied") || strings.Contains(low, "access denied"):
		return &LookupError{Kind: Denied, Permission: perm, Msg: firstLine(msg)}
	case strings.Contains(low, "404") || strings.Contains(low, "not found") || strings.Contains(low, "notfound"):
		return &LookupError{Kind: NotFound, Msg: firstLine(msg)}
	}
	return &LookupError{Kind: Other, Msg: firstLine(msg)}
}

// ClassifyHTTP turns an API error response into a LookupError.
func ClassifyHTTP(status int, body, perm string) error {
	low := strings.ToLower(body)
	switch {
	case strings.Contains(low, "service_disabled") || strings.Contains(low, "has not been used") || strings.Contains(low, "is disabled"):
		return &LookupError{Kind: APIOff, Msg: "the Cloud Monitoring API is turned off in the bucket's project"}
	case status == 401:
		return &LookupError{Kind: NotSignedIn, Msg: "the access token was refused"}
	case status == 403:
		return &LookupError{Kind: Denied, Permission: perm, Msg: firstLine(body)}
	case status == 404:
		return &LookupError{Kind: NotFound, Msg: firstLine(body)}
	}
	return &LookupError{Kind: Other, Msg: fmt.Sprintf("HTTP %d: %s", status, firstLine(body))}
}
