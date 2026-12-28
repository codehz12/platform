// Package browser implements the server side of the managed built-in
// platform-browser plugin: one headless Chromium process per browser view,
// a minimal Chrome DevTools Protocol (CDP) client over a loopback WebSocket,
// semantic element extraction, and size-capped JPEG screenshots.
//
// The package never writes URLs, titles, page content, profile paths, or
// screenshots to logs. Callers are expected to map *Error to their own
// structured error type; the Code strings match the browser.v1 contract.
package browser

import (
	"errors"
	"fmt"
)

// Error codes used by browser.v1. Messages are human-oriented and must not
// contain profile paths or authentication secrets.
const (
	CodeInvalidRequest   = "browser.invalid_request"
	CodeInvalidURL       = "browser.invalid_url"
	CodeLaunchFailed     = "browser.launch_failed"
	CodeNavigationFailed = "browser.navigation_failed"
	CodeUnsupportedKey   = "browser.unsupported_key"
	CodeTimeout          = "browser.timeout"
	CodeSnapshotTooLarge = "browser.snapshot_too_large"
	CodeNotReady         = "browser.not_ready"
)

// Error is a structured browser.v1 error. The plugin converts it to a
// pluginkit.Error so the kernel receives the stable Code field.
type Error struct {
	Code      string
	Message   string
	Retryable bool
}

// Error implements error.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	switch {
	case e.Code == "":
		return e.Message
	case e.Message == "":
		return e.Code
	default:
		return e.Code + ": " + e.Message
	}
}

func errf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// ErrSnapshotTooLarge is returned when a JPEG cannot be reduced under the
// configured payload cap.
var ErrSnapshotTooLarge = &Error{
	Code:    CodeSnapshotTooLarge,
	Message: "snapshot exceeds the payload limit",
}

// ErrorCode returns the browser error code carried by err, or "".
func ErrorCode(err error) string {
	var be *Error
	if errors.As(err, &be) && be != nil {
		return be.Code
	}
	return ""
}
