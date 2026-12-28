package pty

import (
	"errors"
	"reflect"

	"platform/pkg/pluginkit"
)

// 能力级/平台级错误码。消息只面向人，不包含宿主机绝对路径、堆栈或 payload。
func errInvalidSize(msg string) *pluginkit.Error {
	if msg == "" {
		msg = "pty: cols and rows must be integers between 1 and 1000"
	}
	return &pluginkit.Error{Code: "pty.invalid_size", Message: msg, Retryable: false}
}

func errInvalidCwd() *pluginkit.Error {
	return &pluginkit.Error{
		Code:      "pty.invalid_cwd",
		Message:   "pty: cwd must be an existing directory within the workspace root",
		Retryable: false,
	}
}

func errSpawnFailed() *pluginkit.Error {
	return &pluginkit.Error{
		Code:      "pty.spawn_failed",
		Message:   "pty: failed to open pty or start shell",
		Retryable: true,
	}
}

func errLimitExceeded() *pluginkit.Error {
	return &pluginkit.Error{
		Code:      "pty.limit_exceeded",
		Message:   "pty: running terminal instance limit reached",
		Retryable: true,
	}
}

func errPTYIO(msg string) *pluginkit.Error {
	if msg == "" {
		msg = "pty: PTY I/O error"
	}
	return &pluginkit.Error{Code: "pty.io", Message: msg, Retryable: false}
}

func errInstanceNotFound() *pluginkit.Error {
	return &pluginkit.Error{
		Code:      "instance.not_found",
		Message:   "pty: terminal instance not found",
		Retryable: false,
	}
}

func errInstanceStopped() *pluginkit.Error {
	return &pluginkit.Error{
		Code:      "instance.stopped",
		Message:   "pty: terminal instance has stopped",
		Retryable: false,
	}
}

func errPermissionDenied() *pluginkit.Error {
	return &pluginkit.Error{
		Code:      "permission.denied",
		Message:   "pty: operation is not permitted for this session",
		Retryable: false,
	}
}

func errProtocolUnsupported(msg string) *pluginkit.Error {
	if msg == "" {
		msg = "pty: unsupported operation"
	}
	return &pluginkit.Error{Code: "protocol.unsupported", Message: msg, Retryable: false}
}

func errProtocolBadFrame(msg string) *pluginkit.Error {
	if msg == "" {
		msg = "pty: invalid stream frame"
	}
	return &pluginkit.Error{Code: "protocol.bad_frame", Message: msg, Retryable: false}
}

func errInternal(msg string) *pluginkit.Error {
	if msg == "" {
		msg = "pty: internal error"
	}
	return &pluginkit.Error{Code: "internal", Message: msg, Retryable: false}
}

// hostError 把 Host API 返回的错误转换为 *pluginkit.Error，尽量保留 code/message/
// retryable/details。
//
// 真实的 pluginkit Host 客户端把内核错误转换为 *pluginkit.Error（保留 code/
// retryable/details）；本地取消/连接故障则可能是其他错误。为兼容与冻结的本地
// RPC 错误同形的错误结构（Code/Message/Retryable/Details 导出字段）且不 import
// pkg/rpc，这里读取这些字段保留 code；其余未知错误用调用方提供的兜底码与固定
// 消息，避免把底层错误文本（可能含路径/堆栈）透给客户端。
func hostError(err error, fallbackCode, fallbackMsg string, fallbackRetryable bool) *pluginkit.Error {
	if err == nil {
		return nil
	}
	var pe *pluginkit.Error
	if errors.As(err, &pe) {
		if pe == nil {
			return &pluginkit.Error{Code: fallbackCode, Message: fallbackMsg, Retryable: fallbackRetryable}
		}
		if pe.Code != "" {
			return pe
		}
		return &pluginkit.Error{Code: fallbackCode, Message: pe.Message, Retryable: pe.Retryable, Details: pe.Details}
	}
	if fields, ok := errorFields(err); ok {
		code := fields.code
		if code == "" {
			code = fallbackCode
		}
		msg := fields.message
		if msg == "" {
			msg = fallbackMsg
		}
		return &pluginkit.Error{
			Code:      code,
			Message:   msg,
			Retryable: fields.retryable,
			Details:   fields.details,
		}
	}
	return &pluginkit.Error{Code: fallbackCode, Message: fallbackMsg, Retryable: fallbackRetryable}
}

type errFields struct {
	code      string
	message   string
	retryable bool
	details   map[string]any
}

// errorFields 从错误链上找一个带导出 Code string 字段的错误结构（如 *rpc.Error），
// 读取 Code/Message/Retryable/Details。这只是与冻结的本地 RPC 错误结构对齐，
// 不依赖其包类型。
func errorFields(err error) (errFields, bool) {
	for err != nil {
		v := reflect.ValueOf(err)
		for v.IsValid() && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) {
			if v.IsNil() {
				break
			}
			v = v.Elem()
		}
		if v.IsValid() && v.Kind() == reflect.Struct {
			codeField := v.FieldByName("Code")
			if codeField.IsValid() && codeField.Kind() == reflect.String && codeField.CanInterface() {
				fields := errFields{code: codeField.String()}
				if m := v.FieldByName("Message"); m.IsValid() && m.Kind() == reflect.String && m.CanInterface() {
					fields.message = m.String()
				}
				if r := v.FieldByName("Retryable"); r.IsValid() && r.Kind() == reflect.Bool && r.CanInterface() {
					fields.retryable = r.Bool()
				}
				if d := v.FieldByName("Details"); d.IsValid() && d.CanInterface() {
					if details, ok := d.Interface().(map[string]any); ok {
						fields.details = details
					}
				}
				return fields, true
			}
		}
		err = errors.Unwrap(err)
	}
	return errFields{}, false
}
