package kernel

import (
	"context"
	"errors"

	"platform/internal/webtask"
	"platform/pkg/protocol"
)

const webtaskCapability = "webtask.v1"

// WebTask is the narrow kernel dependency for the platform-reserved
// webtask.v1 capability. The concrete service exposes Handle; keeping the
// interface here avoids any plugin/instance routing for this core service.
type WebTask interface {
	Handle(ctx context.Context, op string, params map[string]any) (map[string]any, error)
}

func (k *Kernel) webtaskReady() bool {
	return k.deps.WebTask != nil
}

// handleWebTaskRequest validates the request shape and dispatches directly to
// the core service. It never goes through resolvePlugin/pluginhost.Call.
func (k *Kernel) handleWebTaskRequest(c *kernelConn, h protocol.Header, payload []byte) {
	_ = payload
	if k.deps.WebTask == nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("webtask.unavailable", "web task service is not configured", true))
		return
	}
	switch h.Op {
	case "probe", "download", "retry", "status", "cancel", "list":
	default:
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.unsupported", "webtask.v1: unsupported operation", false))
		return
	}
	if perr := validateWebTaskParams(h.Op, h.Params); perr != nil {
		k.writeResult(c, h, nil, nil, perr)
		return
	}
	ctx, cancel := k.controlContext(c.ctx)
	defer cancel()
	result, err := k.deps.WebTask.Handle(ctx, h.Op, h.Params)
	if err != nil {
		k.writeResult(c, h, nil, nil, k.webTaskError(err))
		return
	}
	if result == nil {
		result = map[string]any{}
	}
	k.writeResult(c, h, result, nil, nil)
}

func validateWebTaskParams(op string, params map[string]any) *protocol.Error {
	if params == nil {
		if op == "list" {
			// list accepts an absent params object or an exact empty object.
			return nil
		}
		return protocol.NewError("webtask.invalid_request", op+" requires a params object", false)
	}
	var allowed, required []string
	switch op {
	case "probe":
		allowed, required = []string{"url"}, []string{"url"}
	case "download":
		allowed, required = []string{"url", "workspaceId", "path"}, []string{"url", "workspaceId", "path"}
	case "retry":
		allowed, required = []string{"jobId"}, []string{"jobId"}
	case "status", "cancel":
		allowed, required = []string{"jobId"}, []string{"jobId"}
	case "list":
		allowed, required = nil, nil
	default:
		return protocol.NewError("protocol.unsupported", "webtask.v1: unsupported operation", false)
	}
	known := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		known[key] = true
	}
	for key := range params {
		if !known[key] {
			return protocol.NewError("webtask.invalid_request", op+" contains an unknown parameter", false)
		}
	}
	for _, key := range required {
		value, ok := params[key]
		if !ok {
			return protocol.NewError("webtask.invalid_request", op+" requires params."+key, false)
		}
		str, ok := value.(string)
		if !ok || str == "" {
			return protocol.NewError("webtask.invalid_request", op+" requires a non-empty string params."+key, false)
		}
	}
	return nil
}

// webTaskError maps service errors to the protocol's error vocabulary. A
// dedicated error type remains the source of code/message/retryable; escaped
// context failures get the matching webtask code, and anything else is an
// internal failure rather than a leaked transport/URL string.
func (k *Kernel) webTaskError(err error) *protocol.Error {
	if err == nil {
		return nil
	}
	var perr *protocol.Error
	if errors.As(err, &perr) && perr != nil {
		return perr
	}
	if werr, ok := webtaskErrorOf(err); ok {
		return protocol.NewError(werr.Code, werr.Message, werr.Retryable)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return protocol.NewError("webtask.timeout", "web task timed out", true)
	case errors.Is(err, context.Canceled):
		return protocol.NewError("webtask.canceled", "web task was canceled", false)
	default:
		return protocol.NewError("internal", "webtask: internal error", false)
	}
}

func webtaskErrorOf(err error) (*webtask.Error, bool) {
	var perr *webtask.Error
	if errors.As(err, &perr) && perr != nil {
		return perr, true
	}
	var verr webtask.Error
	if errors.As(err, &verr) {
		return &verr, true
	}
	return nil, false
}
