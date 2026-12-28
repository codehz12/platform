package pluginkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"platform/pkg/rpc"
)

// hostClient 是插件侧的 Host API 客户端：把 Host 接口方法映射为本地 RPC 的
// host.* 请求，经 rpc.Conn.Call 发给内核并解码 JSON 结果。
type hostClient struct {
	mu   sync.RWMutex
	conn *rpc.Conn
}

// 编译期确认 hostClient 实现 Host 接口。
var _ Host = (*hostClient)(nil)
var _ WorkspaceHost = (*hostClient)(nil)
var _ WebAppHost = (*hostClient)(nil)

// setConn 在本地握手完成后由 dispatcher.serve 绑定连接。
func (c *hostClient) setConn(conn *rpc.Conn) {
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
}

// clearConn 在连接关闭/交接结束后解除引用；只有当前连接匹配时才清除，
// 避免并发场景误清后来的连接（当前实现一次 Serve 只绑定一条连接）。
func (c *hostClient) clearConn(conn *rpc.Conn) {
	c.mu.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	c.mu.Unlock()
}

func (c *hostClient) currentConn() *rpc.Conn {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.conn
}

// call 发送一个 host.* 请求并可选地把 result JSON 解码到 out。
//
// 远端错误（ok:false）由 rpc.Conn.Call 以 *rpc.Error 返回，这里转换为
// *pluginkit.Error，保留 code/retryable/details，使插件不必 import pkg/rpc。
// 本地故障（取消/超时/连接关闭/编码失败）返回明确错误：context 取消/超时保留
// 可用 errors.Is 判断的语义；其他归为 internal 且不泄露内部细节。
func (c *hostClient) call(ctx context.Context, method string, params any, payload []byte, out any) error {
	conn := c.currentConn()
	if conn == nil {
		return &Error{
			Code:      "internal",
			Message:   "pluginkit: host connection is not established",
			Retryable: false,
		}
	}

	res, err := conn.Call(ctx, method, params, payload)
	if err != nil {
		return hostCallError(method, err)
	}
	if out != nil {
		if err := decodeHostResult(method, res.Result, out); err != nil {
			return err
		}
	}
	return nil
}

// hostCallError 把 rpc.Conn.Call 的错误映射为插件 SDK 可见的错误类型。
func hostCallError(method string, err error) error {
	var re *rpc.Error
	if errors.As(err, &re) && re != nil {
		return &Error{
			Code:      re.Code,
			Message:   re.Message,
			Retryable: re.Retryable,
			Details:   re.Details,
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("pluginkit: host %s: %w", method, err)
	}
	return &Error{
		Code:      "internal",
		Message:   "pluginkit: host " + method + " call failed",
		Retryable: false,
	}
}

// decodeHostResult 用 UseNumber 解码 host.* 的 result。空 result 视为无字段；
// 非对象/尾随数据/类型不匹配都是本地协议错误（internal），不暴露底层细节。
func decodeHostResult(method string, raw json.RawMessage, out any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return &Error{
			Code:      "internal",
			Message:   "pluginkit: invalid host " + method + " result",
			Retryable: false,
		}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return &Error{
			Code:      "internal",
			Message:   "pluginkit: invalid host " + method + " result: trailing data",
			Retryable: false,
		}
	}
	return nil
}

// SessionGet 对应 host.session.get，返回当前绑定的 Session 信息。
func (c *hostClient) SessionGet(ctx context.Context) (sessionID, workspaceRoot string, err error) {
	var res struct {
		SessionID     string `json:"sessionId"`
		WorkspaceRoot string `json:"workspaceRoot"`
	}
	if err := c.call(ctx, "host.session.get", struct{}{}, nil, &res); err != nil {
		return "", "", err
	}
	return res.SessionID, res.WorkspaceRoot, nil
}

// InstanceRegister 对应 host.instance.register。
func (c *hostClient) InstanceRegister(ctx context.Context, capability, instanceID string) error {
	params := struct {
		Capability string `json:"capability"`
		InstanceID string `json:"instanceId"`
	}{
		Capability: capability,
		InstanceID: instanceID,
	}
	return c.call(ctx, "host.instance.register", params, nil, nil)
}

// InstanceRegisterInWorkspace 对应 host.instance.register（带 workspaceId）。
func (c *hostClient) InstanceRegisterInWorkspace(ctx context.Context, capability, instanceID, workspaceID string) error {
	params := struct {
		Capability  string `json:"capability"`
		InstanceID  string `json:"instanceId"`
		WorkspaceID string `json:"workspaceId"`
	}{
		Capability:  capability,
		InstanceID:  instanceID,
		WorkspaceID: workspaceID,
	}
	return c.call(ctx, "host.instance.register", params, nil, nil)
}

type hostWorkspaceWire struct {
	WorkspaceID string   `json:"workspaceId"`
	Label       string   `json:"label"`
	Root        string   `json:"root"`
	State       string   `json:"state"`
	Scopes      []string `json:"scopes"`
	Default     bool     `json:"default"`
}

func (w hostWorkspaceWire) info() WorkspaceInfo {
	return WorkspaceInfo{
		WorkspaceID: w.WorkspaceID,
		Label:       w.Label,
		Root:        w.Root,
		State:       w.State,
		Scopes:      append([]string(nil), w.Scopes...),
		Default:     w.Default,
	}
}

// Workspaces 对应 host.workspace.list，仅返回调用插件被授予且 enabled 的
// 工作区（Scopes 为有效 scope 交集，Root 仅插件内部使用）。
func (c *hostClient) Workspaces(ctx context.Context) ([]WorkspaceInfo, error) {
	var res struct {
		Workspaces []hostWorkspaceWire `json:"workspaces"`
	}
	if err := c.call(ctx, "host.workspace.list", struct{}{}, nil, &res); err != nil {
		return nil, err
	}
	out := make([]WorkspaceInfo, 0, len(res.Workspaces))
	for _, w := range res.Workspaces {
		out = append(out, w.info())
	}
	return out, nil
}

// Workspace 对应 host.workspace.get。
func (c *hostClient) Workspace(ctx context.Context, workspaceID string) (WorkspaceInfo, error) {
	var res hostWorkspaceWire
	if err := c.call(ctx, "host.workspace.get", struct {
		WorkspaceID string `json:"workspaceId"`
	}{WorkspaceID: workspaceID}, nil, &res); err != nil {
		return WorkspaceInfo{}, err
	}
	return res.info(), nil
}

// InstanceUnregister 对应 host.instance.unregister。
func (c *hostClient) InstanceUnregister(ctx context.Context, instanceID string) error {
	params := struct {
		InstanceID string `json:"instanceId"`
	}{
		InstanceID: instanceID,
	}
	return c.call(ctx, "host.instance.unregister", params, nil, nil)
}

// StreamOpen 对应 host.stream.open，返回内核分配的 streamId。
func (c *hostClient) StreamOpen(ctx context.Context, spec StreamSpec) (streamID string, err error) {
	params := struct {
		Capability     string    `json:"capability"`
		InstanceID     string    `json:"instanceId,omitempty"`
		Direction      Direction `json:"direction"`
		Content        string    `json:"content"`
		RetentionBytes int       `json:"retentionBytes,omitempty"`
	}{
		Capability:     spec.Capability,
		InstanceID:     spec.InstanceID,
		Direction:      spec.Direction,
		Content:        spec.Content,
		RetentionBytes: spec.RetentionBytes,
	}
	var res struct {
		StreamID string `json:"streamId"`
	}
	if err := c.call(ctx, "host.stream.open", params, nil, &res); err != nil {
		return "", err
	}
	return res.StreamID, nil
}

// StreamWrite 对应 host.stream.write，返回内核分配的帧序号。
// 二进制 payload 原样作为本地 RPC 帧的 payload 发送。
func (c *hostClient) StreamWrite(ctx context.Context, req WriteRequest) (seq uint64, err error) {
	params := struct {
		StreamID string `json:"streamId"`
		Mode     Mode   `json:"mode"`
		Content  string `json:"content,omitempty"`
		Digest   string `json:"digest,omitempty"`
		Error    *Error `json:"error,omitempty"`
	}{
		StreamID: req.StreamID,
		Mode:     req.Mode,
		Content:  req.Content,
		Digest:   req.Digest,
		Error:    req.Error,
	}
	var res struct {
		Seq uint64 `json:"seq"`
	}
	if err := c.call(ctx, "host.stream.write", params, req.Payload, &res); err != nil {
		return 0, err
	}
	return res.Seq, nil
}

// WebAppRegister 对应 host.webapp.register。UpstreamURL 是插件自有的 loopback
// 认证代理地址；cookie/secret 不经过 Host API。
func (c *hostClient) WebAppRegister(ctx context.Context, app WebAppInfo) error {
	params := struct {
		AppID       string `json:"appId"`
		Name        string `json:"name"`
		UpstreamURL string `json:"upstreamUrl"`
	}{AppID: app.AppID, Name: app.Name, UpstreamURL: app.UpstreamURL}
	return c.call(ctx, "host.webapp.register", params, nil, nil)
}

// WebAppUnregister 对应 host.webapp.unregister。
func (c *hostClient) WebAppUnregister(ctx context.Context, appID string) error {
	params := struct {
		AppID string `json:"appId"`
	}{AppID: appID}
	return c.call(ctx, "host.webapp.unregister", params, nil, nil)
}
