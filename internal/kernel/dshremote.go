package kernel

import (
	"context"
	"encoding/json"
	"regexp"
	"time"

	"platform/pkg/protocol"
)

const (
	dshremoteCapability      = "dshremote.v1"
	dshremoteDefaultLimit    = 20
	dshremoteMaxLimit        = 50
	dshremoteMaxOffset       = 10000
	dshremoteDefaultMessages = 20
	dshremoteMaxMessages     = 50
	dshremoteTimeout         = 15 * time.Second
)

var dshremoteSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,200}$`)

// DSHRemote is the narrow kernel dependency for the platform-reserved
// dshremote.v1 semantic read model. Nil keeps minimal P0/P1 assemblies
// unchanged.
type DSHRemote interface {
	Ready() bool
	List(ctx context.Context, offset, limit int) (any, error)
	Snapshot(ctx context.Context, sessionID string, maxMessages int) (any, error)
}

func (k *Kernel) dshremoteReady() bool {
	return k.deps.DSHRemote != nil && k.deps.DSHRemote.Ready()
}

func (k *Kernel) handleDSHRemoteRequest(c *kernelConn, h protocol.Header) {
	if k.deps.DSHRemote == nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("dshremote.unavailable", "DSH remote service is not configured", true))
		return
	}
	if !k.deps.DSHRemote.Ready() {
		k.writeResult(c, h, nil, nil, protocol.NewError("dshremote.unavailable", "DSH remote service is not ready", true))
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, dshremoteTimeout)
	defer cancel()

	var (
		result any
		err    error
	)
	switch h.Op {
	case "sessions.list":
		limit, offset, perr := parseDSHRemoteListParams(h.Params)
		if perr != nil {
			k.writeResult(c, h, nil, nil, perr)
			return
		}
		result, err = k.deps.DSHRemote.List(ctx, offset, limit)
	case "sessions.snapshot":
		sessionID, maxMessages, perr := parseDSHRemoteSnapshotParams(h.Params)
		if perr != nil {
			k.writeResult(c, h, nil, nil, perr)
			return
		}
		result, err = k.deps.DSHRemote.Snapshot(ctx, sessionID, maxMessages)
	default:
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.unsupported", "dshremote.v1: unsupported operation", false))
		return
	}
	if err != nil {
		k.writeResult(c, h, nil, nil, asProtocolError(err))
		return
	}
	raw, mErr := json.Marshal(result)
	if mErr != nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("internal", "dshremote: encode result", false))
		return
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("internal", "dshremote: encode result", false))
		return
	}
	k.writeResult(c, h, out, nil, nil)
}

func parseDSHRemoteListParams(params map[string]any) (limit, offset int, perr *protocol.Error) {
	for key := range params {
		if key != "limit" && key != "offset" {
			return 0, 0, protocol.NewError("dshremote.invalid_request", "sessions.list contains an unknown parameter", false)
		}
	}
	limit = dshremoteDefaultLimit
	offset = 0
	if _, ok := params["limit"]; ok {
		v, valid := uint64Param(params, "limit")
		if !valid || v < 1 || v > dshremoteMaxLimit {
			return 0, 0, protocol.NewError("dshremote.invalid_request", "limit must be an integer between 1 and 50", false)
		}
		limit = int(v)
	}
	if _, ok := params["offset"]; ok {
		v, valid := uint64Param(params, "offset")
		if !valid || v > dshremoteMaxOffset {
			return 0, 0, protocol.NewError("dshremote.invalid_request", "offset must be an integer between 0 and 10000", false)
		}
		offset = int(v)
	}
	return limit, offset, nil
}

func parseDSHRemoteSnapshotParams(params map[string]any) (sessionID string, maxMessages int, perr *protocol.Error) {
	for key := range params {
		if key != "sessionId" && key != "maxMessages" {
			return "", 0, protocol.NewError("dshremote.invalid_request", "sessions.snapshot contains an unknown parameter", false)
		}
	}
	value, ok := params["sessionId"]
	if !ok {
		return "", 0, protocol.NewError("dshremote.invalid_request", "sessionId is required", false)
	}
	sessionID, ok = value.(string)
	if !ok || !dshremoteSessionIDPattern.MatchString(sessionID) {
		return "", 0, protocol.NewError("dshremote.invalid_request", "sessionId is invalid", false)
	}
	maxMessages = dshremoteDefaultMessages
	if _, ok := params["maxMessages"]; ok {
		v, valid := uint64Param(params, "maxMessages")
		if !valid || v < 1 || v > dshremoteMaxMessages {
			return "", 0, protocol.NewError("dshremote.invalid_request", "maxMessages must be an integer between 1 and 50", false)
		}
		maxMessages = int(v)
	}
	return sessionID, maxMessages, nil
}
