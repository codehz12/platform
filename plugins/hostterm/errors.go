package hostterm

import "platform/pkg/pluginkit"

func errUnavailable(message string) *pluginkit.Error {
	return &pluginkit.Error{Code: "hostterm.unavailable", Message: message, Retryable: true}
}

func errInvalidSize(message string) *pluginkit.Error {
	return &pluginkit.Error{Code: "hostterm.invalid_size", Message: message, Retryable: false}
}

func errSessionNotFound() *pluginkit.Error {
	return &pluginkit.Error{Code: "hostterm.session_not_found", Message: "hostterm: session is no longer available", Retryable: false}
}

func errAttachmentNotFound() *pluginkit.Error {
	return &pluginkit.Error{Code: "hostterm.attachment_not_found", Message: "hostterm: attachment not found", Retryable: false}
}

func errAttachFailed() *pluginkit.Error {
	return &pluginkit.Error{Code: "hostterm.attach_failed", Message: "hostterm: failed to attach to host session", Retryable: true}
}

func errProtocolUnsupported(message string) *pluginkit.Error {
	return &pluginkit.Error{Code: "protocol.unsupported", Message: message, Retryable: false}
}

func errProtocolBadFrame(message string) *pluginkit.Error {
	return &pluginkit.Error{Code: "protocol.bad_frame", Message: message, Retryable: false}
}

func errPermissionDenied() *pluginkit.Error {
	return &pluginkit.Error{Code: "permission.denied", Message: "permission denied", Retryable: false}
}

func errInternal(message string) *pluginkit.Error {
	return &pluginkit.Error{Code: "internal", Message: message, Retryable: false}
}
