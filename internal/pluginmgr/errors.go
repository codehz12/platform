package pluginmgr

import (
	"errors"

	"platform/pkg/protocol"
)

// Error codes used by pluginmgr (most are defined in design/plugins/manager.md;
// the additional P1f implementation codes are documented in the package docs).
const (
	CodeNotFound            = "plugin.not_found"
	CodeNotInstalled        = "plugin.not_installed"
	CodeAlreadyInstalled    = "plugin.already_installed"
	CodeVersionNotFound     = "plugin.version_not_found"
	CodeInvalidManifest     = "plugin.invalid_manifest"
	CodeInvalidRequest      = "plugin.invalid_request"
	CodeIncompatible        = "plugin.incompatible"
	CodeCapabilityConflict  = "plugin.capability_conflict"
	CodeSignatureInvalid    = "plugin.signature_invalid"
	CodeHashMismatch        = "plugin.hash_mismatch"
	CodeDownloadFailed      = "plugin.download_failed"
	CodeOperationInProgress = "plugin.operation_in_progress"
	CodeOperationNotFound   = "plugin.operation_not_found"
	CodeDisabled            = "plugin.disabled"

	// Additional package/repository/store diagnostics (P1f implementation).
	CodeInvalidIndex          = "plugin.invalid_index"
	CodeIndexExpired          = "plugin.index_expired"
	CodeInvalidPackage        = "plugin.invalid_package"
	CodeStoreFailed           = "plugin.store_failed"
	CodeOperationCanceled     = "plugin.operation_canceled"
	CodeCapabilityUnavailable = "capability.unavailable"
)

// Error is a typed plugin manager error with a stable code and caller-safe
// message (no host paths, tokens, or raw payloads). It is also returned as a
// *protocol.Error from public operation methods so AdminService can map it.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

func newError(code, message string) error {
	return &protocol.Error{Code: code, Message: message, Retryable: false}
}

func pluginError(code, message string) error {
	return newError(code, message)
}

// ErrorCode returns the stable plugin/core error code carried by err.
func ErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var pe *protocol.Error
	if errors.As(err, &pe) && pe != nil {
		return pe.Code
	}
	var e *Error
	if errors.As(err, &e) && e != nil {
		return e.Code
	}
	return ""
}

func operationFailure(err error) (code, message string) {
	if err == nil {
		return "", ""
	}
	var pe *protocol.Error
	if errors.As(err, &pe) && pe != nil {
		code = pe.Code
		message = pe.Message
	} else {
		var e *Error
		if errors.As(err, &e) && e != nil {
			code = e.Code
			message = e.Message
		}
	}
	if code == "" {
		code = CodeStoreFailed
		message = "plugin operation failed"
	}
	if message == "" {
		message = "plugin operation failed"
	}
	return code, message
}

func operationError(op Operation) error {
	if op.State != StateFailed {
		return nil
	}
	code := op.ErrorCode
	if code == "" {
		code = CodeStoreFailed
	}
	msg := op.ErrorMessage
	if msg == "" {
		msg = "plugin operation failed"
	}
	return newError(code, msg)
}
