package fs

import (
	"errors"
	"os"
	"strings"
	"syscall"

	"platform/pkg/pluginkit"
)

// fs.v1 错误码（design/capabilities/fs/operations.md）。message 只用简短原因，
// 绝不包含宿主绝对路径、堆栈或 payload。
const (
	codeInvalidPath     = "fs.invalid_path"
	codeOutsideRoot     = "fs.outside_root"
	codeInvalidArgument = "fs.invalid_argument"
	codeInvalidCursor   = "fs.invalid_cursor"
	codeNotFound        = "fs.not_found"
	codeExists          = "fs.exists"
	codeNotDir          = "fs.not_dir"
	codeIsDir           = "fs.is_dir"
	codeNotEmpty        = "fs.not_empty"
	codePermission      = "fs.permission_denied"
	codeConflict        = "fs.conflict"
	codeNotSupported    = "fs.not_supported"
	codeTooLarge        = "fs.too_large"
	codeIO              = "fs.io"
	codeUploadNotFound  = "fs.upload_not_found"
	codeUploadMismatch  = "fs.upload_mismatch"
	codeSizeMismatch    = "fs.size_mismatch"
	codeHashMismatch    = "fs.hash_mismatch"

	codeInstanceNotFound = "instance.not_found"
	codeStreamNotFound   = "stream.not_found"
	codeUnsupported      = "protocol.unsupported"
	codeInternal         = "internal"
)

// fsError 是插件返回给本地 RPC 的能力错误（pluginkit.Error 的别名）。
type fsError = pluginkit.Error

func newErr(code, message string, retryable bool) *fsError {
	return &fsError{Code: code, Message: message, Retryable: retryable}
}

func errInternal(message string) error { return newErr(codeInternal, message, false) }
func errInvalidPath() *fsError         { return newErr(codeInvalidPath, "invalid path", false) }
func errOutsideRoot() *fsError {
	return newErr(codeOutsideRoot, "path is outside the workspace root", false)
}
func errInvalidArgument() *fsError { return newErr(codeInvalidArgument, "invalid argument", false) }
func errInvalidArgumentMsg(m string) *fsError {
	return newErr(codeInvalidArgument, m, false)
}
func errInvalidCursor() *fsError { return newErr(codeInvalidCursor, "invalid cursor", false) }
func errNotFound() *fsError      { return newErr(codeNotFound, "not found", false) }
func errExists() *fsError        { return newErr(codeExists, "already exists", false) }
func errNotDir() *fsError        { return newErr(codeNotDir, "not a directory", false) }
func errIsDir() *fsError         { return newErr(codeIsDir, "is a directory", false) }
func errNotEmpty() *fsError      { return newErr(codeNotEmpty, "directory not empty", false) }
func errPermission() *fsError    { return newErr(codePermission, "permission denied", false) }
func errConflict() *fsError      { return newErr(codeConflict, "conflict", false) }
func errNotSupported() *fsError  { return newErr(codeNotSupported, "not supported", false) }
func errTooLarge() *fsError      { return newErr(codeTooLarge, "payload too large", false) }
func errIO() *fsError            { return newErr(codeIO, "i/o error", false) }
func errIOFor(message string) *fsError {
	return newErr(codeIO, message, false)
}
func errUploadNotFound() *fsError { return newErr(codeUploadNotFound, "upload not found", false) }
func errUploadMismatch() *fsError {
	return newErr(codeUploadMismatch, "upload does not match the original request", false)
}
func errSizeMismatch() *fsError     { return newErr(codeSizeMismatch, "upload size mismatch", true) }
func errHashMismatch() *fsError     { return newErr(codeHashMismatch, "hash mismatch", false) }
func errInstanceNotFound() *fsError { return newErr(codeInstanceNotFound, "instance not found", false) }
func errStreamNotFound() *fsError   { return newErr(codeStreamNotFound, "stream not found", false) }
func errUnsupported() *fsError      { return newErr(codeUnsupported, "unsupported operation", false) }

// escapeErrorText 是 os.Root 越界错误的未导出哨兵文本（*os.PathError 内层 Err）。
const escapeErrorText = "path escapes from parent"

// isEscapeError 可靠地识别 os.Root 的越界错误（errPathEscapes 未导出）。
func isEscapeError(err error) bool {
	for e := err; e != nil; {
		if strings.Contains(e.Error(), escapeErrorText) {
			return true
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		e = u.Unwrap()
	}
	return false
}

// mapOSError 把 OS/os.Root 错误映射为能力错误；message 固定为简短原因。
func mapOSError(err error) error {
	if err == nil {
		return nil
	}
	var fe *fsError
	if errors.As(err, &fe) {
		return err
	}
	if isEscapeError(err) {
		return errOutsideRoot()
	}
	switch {
	case errors.Is(err, syscall.ENOENT):
		return errNotFound()
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return errPermission()
	case errors.Is(err, syscall.ENOTDIR):
		return errNotDir()
	case errors.Is(err, syscall.EISDIR):
		return errIsDir()
	case errors.Is(err, syscall.EEXIST):
		return errExists()
	case errors.Is(err, syscall.ENOTEMPTY):
		return errNotEmpty()
	case errors.Is(err, syscall.ELOOP):
		return errIOFor("too many symbolic links")
	case errors.Is(err, syscall.ENAMETOOLONG):
		return errIOFor("path too long")
	case errors.Is(err, syscall.EINVAL):
		return errInvalidArgument()
	default:
		return errIO()
	}
}

// mapWriteTargetError 用于写入/提交后的原子替换（目标是目录的竞争按 fs.is_dir）。
func mapWriteTargetError(err error) error {
	if err == nil {
		return nil
	}
	var fe *fsError
	if errors.As(err, &fe) {
		return err
	}
	if isEscapeError(err) {
		return errOutsideRoot()
	}
	if errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
		return errIsDir()
	}
	return mapOSError(err)
}

// mapRenameError 按 rename 的上下文映射错误；overwrite 影响 EEXIST/EISDIR 的语义。
func mapRenameError(err error, overwrite bool) error {
	if err == nil {
		return nil
	}
	var fe *fsError
	if errors.As(err, &fe) {
		return err
	}
	if isEscapeError(err) {
		return errOutsideRoot()
	}
	switch {
	case errors.Is(err, syscall.EEXIST):
		if overwrite {
			return errConflict()
		}
		return errExists()
	case errors.Is(err, syscall.ENOTEMPTY):
		return errConflict()
	case errors.Is(err, syscall.EISDIR):
		if overwrite {
			return errConflict()
		}
		return errExists()
	case errors.Is(err, syscall.EINVAL):
		return errConflict()
	default:
		return mapOSError(err)
	}
}

// osErrReason 返回不含路径的错误原因（用于 Init 的诊断日志）。
func osErrReason(err error) string {
	if err == nil {
		return ""
	}
	if isEscapeError(err) {
		return escapeErrorText
	}
	var pe *os.PathError
	if errors.As(err, &pe) && pe.Err != nil {
		return pe.Err.Error()
	}
	var le *os.LinkError
	if errors.As(err, &le) && le.Err != nil {
		return le.Err.Error()
	}
	return err.Error()
}
