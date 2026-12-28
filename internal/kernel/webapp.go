package kernel

import (
	"encoding/json"

	"platform/pkg/protocol"
)

const webappCapability = "webapp.v1"

// WebApps is the narrow kernel dependency for the platform-reserved
// webapp.v1 capability. The webapp.Service implements it; nil keeps P0/P1
// test assemblies and behavior unchanged.
type WebApps interface {
	Ready() bool
	List(deviceID string) (any, error)
	Open(deviceID, appID string) (any, error)
	Renew(deviceID, viewID string) (any, error)
	Close(deviceID, viewID string) (any, error)
}

func (k *Kernel) webappReady() bool {
	return k.deps.WebApps != nil && k.deps.WebApps.Ready()
}

func (k *Kernel) handleWebAppRequest(c *kernelConn, h protocol.Header, payload []byte) {
	_ = payload
	if k.deps.WebApps == nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("webapp.unavailable", "web application service is not configured", true))
		return
	}
	var (
		result any
		err    error
	)
	deviceID := c.deviceIDValue()
	switch h.Op {
	case "list":
		result, err = k.deps.WebApps.List(deviceID)
	case "open":
		appID, ok := stringParam(h.Params, "appId")
		if !ok || appID == "" {
			k.writeResult(c, h, nil, nil, protocol.NewError("webapp.invalid_request", "open requires params.appId", false))
			return
		}
		result, err = k.deps.WebApps.Open(deviceID, appID)
	case "renew":
		viewID, ok := stringParam(h.Params, "viewId")
		if !ok || viewID == "" {
			k.writeResult(c, h, nil, nil, protocol.NewError("webapp.invalid_request", "renew requires params.viewId", false))
			return
		}
		result, err = k.deps.WebApps.Renew(deviceID, viewID)
	case "close":
		viewID, ok := stringParam(h.Params, "viewId")
		if !ok || viewID == "" {
			k.writeResult(c, h, nil, nil, protocol.NewError("webapp.invalid_request", "close requires params.viewId", false))
			return
		}
		result, err = k.deps.WebApps.Close(deviceID, viewID)
	default:
		k.writeResult(c, h, nil, nil, protocol.NewError("protocol.unsupported", "webapp.v1: unsupported operation", false))
		return
	}
	if err != nil {
		k.writeResult(c, h, nil, nil, asProtocolError(err))
		return
	}
	// Results are typed structs with lowerCamel JSON tags; convert to the
	// map-shaped result envelope expected by writeResult.
	raw, mErr := json.Marshal(result)
	if mErr != nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("internal", "webapp: encode result", false))
		return
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		k.writeResult(c, h, nil, nil, protocol.NewError("internal", "webapp: encode result", false))
		return
	}
	k.writeResult(c, h, out, nil, nil)
}
