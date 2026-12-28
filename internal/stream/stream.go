// Package stream 实现服务端流管理器：server→client 的序号/确认/保留/补发，
// client→server 的串行 apply 与累计确认，以及过期、生命周期和资源限制。
//
// 本包只依赖 pkg/protocol 与标准库，不 import kernel 或 pluginhost。
// 关键并发约束：流状态由 Manager.mu 保护；持锁期间绝不调用 Attachment.Send、
// Applier.Apply 或 Notifier.StreamClosed。
package stream

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"platform/pkg/protocol"
)

const (
	// defaultRetentionBytes 是每流 server→client 未确认缓存的默认保留上限。
	defaultRetentionBytes = 1 << 20 // 1 MiB
	// defaultMaxStreams 是流表默认上限（含已结束但保留中的流）。
	defaultMaxStreams = 1024
	// defaultMaxTotalBytes 是全部流缓存（未确认输出 + 待交付输入）的默认总上限。
	defaultMaxTotalBytes = 64 << 20 // 64 MiB
	// defaultNoAttachRetention 是无附着流的默认保留时间。
	defaultNoAttachRetention = 5 * time.Minute
	// defaultSweepInterval 是过期扫描的默认周期。
	defaultSweepInterval = 30 * time.Second
	// notifyQueueSize 是关闭通知队列容量；满时丢弃（尽力通知）。
	notifyQueueSize = 256
	// tombstoneLimit 是“已过期/已关闭”墓碑表的容量上限，用于区分
	// stream.expired 与从未存在过的 stream.not_found。
	tombstoneLimit = 8192
)

// Options 是流管理器的资源配置。
//
// 零值字段按以下默认值回退：WindowBytes → ProtocolLimits.StreamWindow
// （再回退 256 KiB）；RetentionBytes → 1 MiB；NoAttachRetention → 5 分钟；
// MaxStreams → 1024；MaxTotalBytes → 64 MiB；SweepInterval → 30 秒。
// ProtocolLimits 中逐字段为 0 时回退 protocol.DefaultLimits() 的对应值。
type Options struct {
	WindowBytes       int
	RetentionBytes    int
	NoAttachRetention time.Duration
	MaxStreams        int
	MaxTotalBytes     int64

	// ProtocolLimits 是帧/ack 编码限制（protocol.Encode 使用）。
	ProtocolLimits protocol.Limits
	// Now 是可注入的时钟；nil 回退 time.Now。
	Now func() time.Time
	// SweepInterval 是过期扫描间隔；<=0 回退 30 秒。
	SweepInterval time.Duration
}

// OpenSpec 是新建流所需的归属与内容描述。
//
// SessionID、Capability、Content 必填；PluginID 可留空（由 Open 的 pluginID
// 归一化），非空时必须与之一致；InstanceID 可为空（纯请求内的临时流）。
type OpenSpec struct {
	SessionID      string
	PluginID       string
	Capability     string
	InstanceID     string
	Direction      protocol.Direction
	Content        string
	RetentionBytes int
}

// OutFrame 是插件向流管理器提交、准备发往客户端的帧。
type OutFrame struct {
	Mode    protocol.Mode
	Content string
	Digest  string
	Error   *protocol.Error
	Payload []byte
}

// InFrame 是客户端经连接送入流管理器、准备交给插件应用的帧。
type InFrame struct {
	StreamID string
	Seq      uint64
	Mode     protocol.Mode
	Content  string
	Digest   string
	Payload  []byte
}

// Attachment 表示一条连接对流的管理句柄，由 kernel 的连接实现。
// ID 必须在所有活跃连接中唯一：流管理器用它识别“当前附着”，旧连接迟到
// 的 ack / 帧因 ID 不再匹配而被忽略。
type Attachment interface {
	ID() string
	Send(raw []byte) error
}

// Applier 把 client→server 帧交给对应插件应用，由 pluginhost 实现。
// 插件成功应用后才算已确认：Apply 返回 nil 才会推进 appliedSeq 并发送 ack。
type Applier interface {
	Apply(ctx context.Context, pluginID, streamID string, seq uint64, f InFrame) error
}

// Notifier 在流过期或被强制关闭时收到通知，由 kernel/pluginhost 实现
// （通常转成 plugin.stream.closed notice）。通知经有界队列后由独立 goroutine
// 异步调用，不持有流管理器锁，也不阻塞关键路径；队列满时丢弃。
// 实现可能被并发调用，且可能晚于 Close 返回才完成：不要假设与 Close 同步。
type Notifier interface {
	StreamClosed(pluginID, streamID string)
}

type stream struct {
	id         string
	sessionID  string
	pluginID   string
	capability string
	instanceID string
	content    string
	direction  protocol.Direction

	retentionBytes int
	windowBytes    int
	createdAt      time.Time

	ended     bool
	endSeq    uint64
	endQueued bool // client→server：end 已入队/在途，未确认

	nextSeq    uint64 // server→client：最后一个已分配 seq
	ackedSeq   uint64
	sentSeq    uint64 // 曾尝试发送的最大 seq（跨附着保留）
	appliedSeq uint64 // client→server：最后一个 apply 成功的 seq

	frames        []*outFrame // server→client 未确认帧，seq 递增
	retainedBytes int
	sentBytes     int // 已计入未确认窗口的字节（seq <= sentSeq）
	inbound       []InFrame
	inboundBytes  int

	att        Attachment
	attID      string
	attGen     uint64
	detachedAt time.Time // 当前无附着时的计时起点；附着中为零值
	sendNext   uint64    // 当前附着下一条待发送 seq

	closed bool
	done   chan struct{}
	notify chan struct{} // 状态变化广播（关闭后立即替换）
	ctx    context.Context
	cancel context.CancelFunc
}

type outFrame struct {
	seq        uint64
	payloadLen int
	raw        []byte // 已编码的完整客户端协议帧
}

type notification struct {
	pluginID string
	streamID string
}

// Manager 是流管理器。
type Manager struct {
	mu sync.Mutex

	limits         protocol.Limits
	windowBytes    int
	retentionBytes int
	noAttach       time.Duration
	maxStreams     int
	maxTotalBytes  int64
	nowFn          func() time.Time
	sweepInterval  time.Duration

	streams        map[string]*stream
	tombstones     map[string]struct{}
	tombstoneOrder []string
	totalBytes     int64

	applier Applier

	notifierMu sync.RWMutex
	notifier   Notifier
	notifyCh   chan notification

	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	closed    bool
	closeDone chan struct{}
	wg        sync.WaitGroup
}

// NewManager 用给定资源配置构造流管理器，并启动过期扫描与通知 worker。
func NewManager(opts Options) *Manager {
	opts, limits := normalizeOptions(opts)
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		limits:         limits,
		windowBytes:    opts.WindowBytes,
		retentionBytes: opts.RetentionBytes,
		noAttach:       opts.NoAttachRetention,
		maxStreams:     opts.MaxStreams,
		maxTotalBytes:  opts.MaxTotalBytes,
		nowFn:          opts.Now,
		sweepInterval:  opts.SweepInterval,
		streams:        make(map[string]*stream),
		tombstones:     make(map[string]struct{}),
		notifyCh:       make(chan notification, notifyQueueSize),
		ctx:            ctx,
		cancel:         cancel,
		done:           make(chan struct{}),
		closeDone:      make(chan struct{}),
	}
	m.wg.Add(2)
	go m.runSweeper()
	go m.runNotifier()
	return m
}

func normalizeOptions(opts Options) (Options, protocol.Limits) {
	def := protocol.DefaultLimits()
	l := opts.ProtocolLimits
	if l.MaxHeader <= 0 {
		l.MaxHeader = def.MaxHeader
	}
	if l.MaxPayload <= 0 {
		l.MaxPayload = def.MaxPayload
	}
	if l.StreamWindow <= 0 {
		l.StreamWindow = def.StreamWindow
	}
	if l.HeartbeatIntervalMs <= 0 {
		l.HeartbeatIntervalMs = def.HeartbeatIntervalMs
	}
	if l.HeartbeatTimeoutMs <= 0 {
		l.HeartbeatTimeoutMs = def.HeartbeatTimeoutMs
	}
	opts.ProtocolLimits = l

	if opts.WindowBytes <= 0 {
		opts.WindowBytes = l.StreamWindow
	}
	if opts.RetentionBytes <= 0 {
		opts.RetentionBytes = defaultRetentionBytes
	}
	if opts.NoAttachRetention <= 0 {
		opts.NoAttachRetention = defaultNoAttachRetention
	}
	if opts.MaxStreams <= 0 {
		opts.MaxStreams = defaultMaxStreams
	}
	if opts.MaxTotalBytes <= 0 {
		opts.MaxTotalBytes = defaultMaxTotalBytes
	}
	if opts.SweepInterval <= 0 {
		opts.SweepInterval = defaultSweepInterval
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return opts, l
}

func (m *Manager) now() time.Time { return m.nowFn() }

// ---------------------------------------------------------------------------
// 错误码
// ---------------------------------------------------------------------------

func errBadFrame(msg string) error {
	return protocol.NewError("protocol.bad_frame", "stream: "+msg, false)
}

func errNotFound() error {
	return protocol.NewError("stream.not_found", "stream not found", false)
}

func errExpired() error {
	return protocol.NewError("stream.expired", "stream expired and cannot be recovered", false)
}

func errClosed(msg string) error {
	return protocol.NewError("stream.closed", "stream: "+msg, false)
}

func errWrongDirection() error {
	return protocol.NewError("stream.wrong_direction", "stream: wrong direction for this operation", false)
}

func errPermissionDenied() error {
	return protocol.NewError("permission.denied", "stream: plugin does not own this stream", false)
}

func errQuota(msg string) error {
	return protocol.NewError("quota.exceeded", "stream: "+msg, false)
}

func errManagerClosed() error {
	return protocol.NewError("unavailable", "stream: manager is closed", false)
}

func validMode(mode protocol.Mode) bool {
	switch mode {
	case protocol.ModeDelta, protocol.ModeSnapshot, protocol.ModeReset, protocol.ModeEnd:
		return true
	default:
		return false
	}
}

// normalizeCause 把任意 cause 映射为结束帧里的 *protocol.Error：
// 已是 *protocol.Error（含包装）则原样返回；context 取消/超时映射为 internal；
// 其它错误映射为 capability.unavailable。
func normalizeCause(cause error) *protocol.Error {
	if cause == nil {
		return protocol.NewError("capability.unavailable", "stream closed", false)
	}
	var pe *protocol.Error
	if errors.As(cause, &pe) && pe != nil {
		return pe
	}
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return protocol.NewError("internal", "stream closed: "+cause.Error(), false)
	}
	msg := cause.Error()
	if msg == "" {
		msg = "stream closed"
	}
	return protocol.NewError("capability.unavailable", msg, false)
}

// ---------------------------------------------------------------------------
// 内部辅助（均要求已持有 Manager.mu）
// ---------------------------------------------------------------------------

func (m *Manager) newStreamIDLocked() (string, error) {
	var buf [16]byte
	for i := 0; i < 8; i++ {
		if _, err := rand.Read(buf[:]); err != nil {
			return "", protocol.NewError("internal", "stream: generate streamId: "+err.Error(), false)
		}
		id := "st-" + hex.EncodeToString(buf[:])
		if _, exists := m.streams[id]; !exists {
			if _, tomb := m.tombstones[id]; !tomb {
				return id, nil
			}
		}
	}
	return "", protocol.NewError("internal", "stream: unable to allocate a unique streamId", false)
}

// broadcastLocked 唤醒所有等待该流状态变化的 goroutine。
func (s *stream) broadcastLocked() {
	close(s.notify)
	s.notify = make(chan struct{})
}

func (m *Manager) addTombstoneLocked(id string) {
	if _, ok := m.tombstones[id]; ok {
		return
	}
	m.tombstones[id] = struct{}{}
	m.tombstoneOrder = append(m.tombstoneOrder, id)
	for len(m.tombstoneOrder) > tombstoneLimit {
		old := m.tombstoneOrder[0]
		m.tombstoneOrder = m.tombstoneOrder[1:]
		delete(m.tombstones, old)
	}
}

func (m *Manager) queueClosedLocked(pluginID, streamID string) {
	select {
	case m.notifyCh <- notification{pluginID: pluginID, streamID: streamID}:
	default:
	}
}

// removeStreamLocked 从注册表删除一条流并唤醒其等待者/协程。
// tombstone 为 true 时记录墓碑（之后 Attach 返回 stream.expired）；
// notify 为 true 时排队一条 StreamClosed 通知。
func (m *Manager) removeStreamLocked(s *stream, tombstone, notify bool) {
	if s.closed {
		return
	}
	m.totalBytes -= int64(s.retainedBytes + s.inboundBytes)
	if m.totalBytes < 0 {
		m.totalBytes = 0
	}
	s.retainedBytes = 0
	s.sentBytes = 0
	s.frames = nil
	s.inboundBytes = 0
	s.inbound = nil
	delete(m.streams, s.id)
	s.closed = true
	s.cancel()
	close(s.done)
	s.broadcastLocked()
	if tombstone {
		m.addTombstoneLocked(s.id)
	}
	if notify {
		m.queueClosedLocked(s.pluginID, s.id)
	}
}

// expireIfNeededLocked 检查并清理“无附着超过保留期”的流。
// 返回 true 表示该流已经过期/被清理。
func (m *Manager) expireIfNeededLocked(s *stream, now time.Time) bool {
	if s.closed {
		return true
	}
	if s.att != nil {
		return false
	}
	if s.detachedAt.IsZero() {
		return false
	}
	if now.Sub(s.detachedAt) <= m.noAttach {
		return false
	}
	m.removeStreamLocked(s, true, true)
	return true
}

// sweepExpired 扫描并清理所有无附着超期的流。测试可直接用假时钟调用。
func (m *Manager) sweepExpired(now time.Time) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	for _, s := range m.streams {
		m.expireIfNeededLocked(s, now)
	}
	m.mu.Unlock()
}

func (m *Manager) runSweeper() {
	defer m.wg.Done()
	t := time.NewTicker(m.sweepInterval)
	defer t.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-t.C:
			m.sweepExpired(m.now())
		}
	}
}

func (m *Manager) runNotifier() {
	defer m.wg.Done()
	for {
		select {
		case <-m.done:
			return
		default:
		}
		select {
		case <-m.done:
			return
		case n := <-m.notifyCh:
			m.notifierMu.RLock()
			notifier := m.notifier
			m.notifierMu.RUnlock()
			if notifier != nil {
				// 在独立 goroutine 中调用：Notifier 慢/阻塞既不会卡住通知
				// worker，也不会让 Close 等待它（见 Close 文档）。
				go notifier.StreamClosed(n.pluginID, n.streamID)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 配置/注入
// ---------------------------------------------------------------------------

// SetApplier 注入 client→server 帧的应用器；并发安全，可在构造后调用。
func (m *Manager) SetApplier(a Applier) {
	m.mu.Lock()
	m.applier = a
	m.mu.Unlock()
}

// SetNotifier 注入流关闭通知器；并发安全。通知在独立 goroutine 中异步调用。
func (m *Manager) SetNotifier(n Notifier) {
	m.notifierMu.Lock()
	m.notifier = n
	m.notifierMu.Unlock()
}

// ---------------------------------------------------------------------------
// Open
// ---------------------------------------------------------------------------

// Open 新建一条流并返回服务端分配的不可猜测 streamId（st- + 16 字节随机 hex）。
func (m *Manager) Open(ctx context.Context, pluginID string, spec OpenSpec) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if pluginID == "" {
		return "", errBadFrame("pluginId is required")
	}
	if spec.PluginID != "" && spec.PluginID != pluginID {
		return "", errPermissionDenied()
	}
	if spec.SessionID == "" {
		return "", errBadFrame("sessionId is required")
	}
	if spec.Capability == "" {
		return "", errBadFrame("capability is required")
	}
	if spec.Content == "" {
		return "", errBadFrame("content is required")
	}
	switch spec.Direction {
	case protocol.DirectionServerToClient, protocol.DirectionClientToServer:
	case "":
		return "", errBadFrame("direction is required")
	default:
		return "", errBadFrame("invalid direction")
	}
	if spec.RetentionBytes < 0 {
		return "", errBadFrame("retentionBytes must not be negative")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", errManagerClosed()
	}
	now := m.now()
	// 用假时钟时，先清理已过期的流再判断流数上限。
	for _, s := range m.streams {
		m.expireIfNeededLocked(s, now)
	}
	if len(m.streams) >= m.maxStreams {
		return "", errQuota("max streams limit reached")
	}

	retention := m.retentionBytes
	if spec.RetentionBytes > 0 && spec.RetentionBytes < retention {
		retention = spec.RetentionBytes
	}

	id, err := m.newStreamIDLocked()
	if err != nil {
		return "", err
	}
	sctx, cancel := context.WithCancel(m.ctx)
	s := &stream{
		id:             id,
		sessionID:      spec.SessionID,
		pluginID:       pluginID,
		capability:     spec.Capability,
		instanceID:     spec.InstanceID,
		content:        spec.Content,
		direction:      spec.Direction,
		retentionBytes: retention,
		windowBytes:    m.windowBytes,
		createdAt:      now,
		detachedAt:     now, // 尚未附着，从创建时刻起算无附着保留期
		done:           make(chan struct{}),
		notify:         make(chan struct{}),
		ctx:            sctx,
		cancel:         cancel,
	}
	m.streams[id] = s
	m.wg.Add(1)
	if spec.Direction == protocol.DirectionServerToClient {
		go m.runSender(s)
	} else {
		go m.runWorker(s)
	}
	return id, nil
}

// ---------------------------------------------------------------------------
// Write（server→client）
// ---------------------------------------------------------------------------

// Write 为 server→client 流提交一帧，由管理器分配从 1 递增的 seq。
//
// 语义：
//   - 帧 payload 超过 ProtocolLimits.MaxPayload 时返回 protocol.bad_frame
//     （固定选择：上层能力负责切块；不在此处返回 fs.too_large）。
//   - 流未确认缓存达到保留上限时等待（不持锁睡眠），由 ack、流关闭、ctx 取消
//     或 Close 唤醒；等待期间不分配 seq。
//   - 总缓存达到 MaxTotalBytes 时立即返回 quota.exceeded（硬拒绝，不 OOM）。
//   - mode:"end" 后禁止再写（stream.closed）；end 帧仍缓存直到被 ack。
//   - 帧在入缓存前编码为完整客户端协议帧（protocol.Encode）。
//
// 保留上限策略（不静默丢最旧帧）：
//   - 有当前附着且保留已满：等待 ack/断开/关闭/ctx 取消；等待可被唤醒并
//     重新判断，不会忙轮询。
//   - 当前无附着且加入新帧将超过 retentionBytes：不等待，立即把流标记为
//     不可恢复（从活动流移除、记墓碑、清缓存并异步通知），本 Write 返回
//     stream.closed；之后 Attach 返回 stream.expired。这样断线期间输出超过
//     保留窗口时不会永久阻塞插件（T-REC-02/T-STR-05）。
//   - 有附着但单帧本身超过 retentionBytes：quota.exceeded（永远放不下，不挂起）。
//
// 已挂起的 Write 在 Detach 后若空间仍不足，会被广播唤醒并走无附着过期规则。
func (m *Manager) Write(ctx context.Context, pluginID, streamID string, f OutFrame) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if pluginID == "" {
		return 0, errBadFrame("pluginId is required")
	}
	if streamID == "" {
		return 0, errBadFrame("streamId is required")
	}
	if !validMode(f.Mode) {
		return 0, errBadFrame("invalid or missing mode")
	}
	if len(f.Payload) > m.limits.MaxPayload {
		return 0, errBadFrame("payload exceeds maxPayload")
	}

	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return 0, errManagerClosed()
		}
		s := m.streams[streamID]
		if s == nil {
			_, tomb := m.tombstones[streamID]
			m.mu.Unlock()
			if tomb {
				// host-api 契约：已结束/已过期统一以 stream.closed 结束挂起的写入。
				return 0, errClosed("stream is closed or expired")
			}
			return 0, errNotFound()
		}
		if m.expireIfNeededLocked(s, m.now()) {
			m.mu.Unlock()
			return 0, errClosed("stream expired while waiting")
		}
		if s.pluginID != pluginID {
			m.mu.Unlock()
			return 0, errPermissionDenied()
		}
		if s.direction != protocol.DirectionServerToClient {
			m.mu.Unlock()
			return 0, errWrongDirection()
		}
		if s.ended {
			m.mu.Unlock()
			return 0, errClosed("stream has ended")
		}

		n := len(f.Payload)
		overflow := s.retainedBytes+n > s.retentionBytes
		if overflow && s.att == nil {
			// 无附着时不能靠客户端 ack 释放空间：按不可恢复过期处理，
			// 让断线期间的输出溢出确定地变成 stream.expired（而不是挂死）。
			m.removeStreamLocked(s, true, true)
			m.mu.Unlock()
			return 0, errClosed("stream retention exceeded while detached")
		}
		if overflow && n > s.retentionBytes {
			// 有附着但单帧大于整个保留窗口：即便 ack 全部旧帧也放不下。
			m.mu.Unlock()
			return 0, errQuota("frame payload exceeds stream retention limit")
		}
		if m.totalBytes+int64(n) > m.maxTotalBytes {
			m.mu.Unlock()
			return 0, errQuota("total stream cache limit reached")
		}
		if overflow {
			// 有附着且保留已满：背压等待 ack 或状态变化后再重新判断。
			ch := s.notify
			m.mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-m.done:
				return 0, errManagerClosed()
			}
			continue
		}

		seq := s.nextSeq + 1
		raw, err := protocol.Encode(protocol.Header{
			V:         protocol.ProtocolVersion,
			Kind:      protocol.KindFrame,
			SessionID: s.sessionID,
			StreamID:  s.id,
			Seq:       seq,
			Mode:      f.Mode,
			Content:   f.Content,
			Digest:    f.Digest,
			Error:     f.Error,
		}, f.Payload, m.limits)
		if err != nil {
			m.mu.Unlock()
			return 0, err
		}

		s.nextSeq = seq
		s.frames = append(s.frames, &outFrame{seq: seq, payloadLen: n, raw: raw})
		s.retainedBytes += n
		m.totalBytes += int64(n)
		if f.Mode == protocol.ModeEnd {
			s.ended = true
			s.endSeq = seq
		}
		s.broadcastLocked()
		m.mu.Unlock()
		return seq, nil
	}
}

// runSender 是每条 server→client 流的发送协程：按 seq 顺序发送、受未确认
// 窗口限制、重附着后按 sendNext 补发。持锁时只读状态/取帧，锁外调用 Send。
func (m *Manager) runSender(s *stream) {
	defer m.wg.Done()
	for {
		m.mu.Lock()
		if s.closed || m.closed {
			m.mu.Unlock()
			return
		}
		if s.att == nil {
			ch := s.notify
			m.mu.Unlock()
			select {
			case <-ch:
			case <-s.done:
				return
			}
			continue
		}

		var frame *outFrame
		for _, f := range s.frames {
			if f.seq >= s.sendNext {
				frame = f
				break
			}
		}
		if frame == nil {
			ch := s.notify
			m.mu.Unlock()
			select {
			case <-ch:
			case <-s.done:
				return
			}
			continue
		}

		// 未确认窗口：只对新帧（seq > sentSeq）生效；重发已在窗口计数中的帧
		// 不会增加未确认字节，若也受窗口限制会在满窗口重连时死锁。
		if frame.seq > s.sentSeq && s.sentBytes > 0 && s.sentBytes+frame.payloadLen > s.windowBytes {
			ch := s.notify
			m.mu.Unlock()
			select {
			case <-ch:
			case <-s.done:
				return
			}
			continue
		}

		att := s.att
		gen := s.attGen
		raw := frame.raw
		s.sendNext = frame.seq + 1
		if frame.seq > s.sentSeq {
			s.sentSeq = frame.seq
			s.sentBytes += frame.payloadLen
		}
		m.mu.Unlock()

		if err := att.Send(raw); err != nil {
			m.mu.Lock()
			if !s.closed && s.attGen == gen {
				// 发送失败：保留未确认缓存，解除当前附着以等待重附着；
				// 重新附着后按客户端 cursor 从游标处补发。
				s.att = nil
				s.attID = ""
				s.attGen++
				s.detachedAt = m.now()
				s.broadcastLocked()
			}
			m.mu.Unlock()
		}
	}
}

// ---------------------------------------------------------------------------
// 附着/解除附着/确认
// ---------------------------------------------------------------------------

// Attach 把流附着到连接并返回 fromSeq。
//
// server→client：cursor 是客户端最后已应用的 seq，必须落在
// [ackedSeq, sentSeq] 内，否则返回 stream.expired。校验通过后把
// ackedSeq 推进到 cursor 并释放 ≤cursor 的帧/字节（cursor 即已应用确认，
// 避免最后一次 ack 丢失后重连死锁）；高于 cursor 的未确认缓存继续保留
// 并从 cursor+1 起补发，返回 fromSeq=cursor+1（允许 cursor==sentSeq →
// fromSeq=sentSeq+1）。附着替换旧连接并触发补发。
//
// end 帧边界：若 cursor 已覆盖 end 帧（cursor >= endSeq），本次 Attach 仍
// 成功返回 fromSeq，但随后立即按正常完成回收该流（不记墓碑、不通知），
// 之后 Attach 得 stream.not_found；若 cursor 尚未覆盖 end 帧，则 end 帧
// 继续保留并在本次附着后补发，直到被 ack。
// client→server：忽略客户端 cursor，返回 fromSeq=appliedSeq+1。
// 流不存在返回 stream.not_found；已过期/已关闭（墓碑）或不可恢复返回 stream.expired。
func (m *Manager) Attach(conn Attachment, streamID string, cursor uint64) (uint64, error) {
	if conn == nil {
		return 0, errBadFrame("attachment is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, errManagerClosed()
	}
	now := m.now()

	s := m.streams[streamID]
	if s != nil && m.expireIfNeededLocked(s, now) {
		return 0, errExpired()
	}
	if s == nil {
		if _, tomb := m.tombstones[streamID]; tomb {
			return 0, errExpired()
		}
		return 0, errNotFound()
	}
	if s.direction == protocol.DirectionServerToClient {
		if cursor > s.sentSeq || cursor < s.ackedSeq {
			return 0, errExpired()
		}
		from := cursor + 1
		// 把客户端游标视为已应用确认：推进 ackedSeq 并释放 ≤cursor 的帧。
		// cursor <= sentSeq，因此被释放的帧必然已计入 sentBytes。
		if cursor > s.ackedSeq {
			s.ackedSeq = cursor
			m.releaseAckedFramesLocked(s, cursor)
		}
		if s.ended && cursor >= s.endSeq {
			// 客户端已应用 end 帧：本次 attach 仍返回成功（fromSeq=end+1），
			// 但流随即按正常完成回收。之后 Attach 得 stream.not_found。
			m.removeStreamLocked(s, false, false)
			return from, nil
		}
		s.att = conn
		s.attID = conn.ID()
		s.attGen++
		s.detachedAt = time.Time{}
		s.sendNext = from
		s.broadcastLocked()
		return from, nil
	}

	// client→server：游标不用于回退。
	from := s.appliedSeq + 1
	s.att = conn
	s.attID = conn.ID()
	s.attGen++
	s.detachedAt = time.Time{}
	s.broadcastLocked()
	return from, nil
}

// Detach 解除当前连接对流的附着并开始无附着保留计时。
// 非当前附着（旧连接）的 detach 被忽略。流不存在返回 stream.not_found，
// 已过期/关闭返回 stream.expired。
func (m *Manager) Detach(conn Attachment, streamID string) error {
	if conn == nil {
		return errBadFrame("attachment is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errManagerClosed()
	}
	s := m.streams[streamID]
	if s != nil && m.expireIfNeededLocked(s, m.now()) {
		return errExpired()
	}
	if s == nil {
		if _, tomb := m.tombstones[streamID]; tomb {
			return errExpired()
		}
		return errNotFound()
	}
	if s.att == nil || s.attID != conn.ID() {
		return nil
	}
	s.att = nil
	s.attID = ""
	s.attGen++
	s.detachedAt = m.now()
	s.broadcastLocked()
	return nil
}

// DetachAll 解除该连接附着的全部流（连接断开时由内核调用），并开始每条流的
// 无附着保留计时。不停止实例、不丢弃缓存。
func (m *Manager) DetachAll(conn Attachment) {
	if conn == nil {
		return
	}
	id := conn.ID()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	now := m.now()
	for _, s := range m.streams {
		if s.att == nil || s.attID != id {
			continue
		}
		s.att = nil
		s.attID = ""
		s.attGen++
		s.detachedAt = now
		s.broadcastLocked()
	}
}

// releaseAckedFramesLocked 释放 seq <= limit 的未确认帧并扣减保留/总缓存/
// 窗口字节。调用者必须保证这些帧都已计入 sentBytes（即 limit <= sentSeq）。
func (m *Manager) releaseAckedFramesLocked(s *stream, limit uint64) {
	cut := 0
	for ; cut < len(s.frames); cut++ {
		f := s.frames[cut]
		if f.seq > limit {
			break
		}
		s.retainedBytes -= f.payloadLen
		m.totalBytes -= int64(f.payloadLen)
		s.sentBytes -= f.payloadLen
	}
	s.frames = s.frames[cut:]
	if m.totalBytes < 0 {
		m.totalBytes = 0
	}
	if s.sentBytes < 0 {
		s.sentBytes = 0
	}
}

// Ack 推进 server→client 流的累计确认并释放已确认帧/字节。
//
// 仅当前附着的 server→client 流有效：旧连接/无附着的 ack 被忽略；未知或
// 已回收/过期的流也忽略（幂等）；对 client→server 流返回 stream.wrong_direction；
// seq > sentSeq 返回 protocol.bad_frame；seq <= ackedSeq 幂等。
// end 帧被确认后立即回收该流（之后 Attach 返回 stream.not_found）。
func (m *Manager) Ack(conn Attachment, streamID string, seq uint64) error {
	if conn == nil {
		return errBadFrame("attachment is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errManagerClosed()
	}
	s := m.streams[streamID]
	if s == nil {
		return nil
	}
	if s.direction != protocol.DirectionServerToClient {
		if m.expireIfNeededLocked(s, m.now()) {
			return nil
		}
		return errWrongDirection()
	}
	if m.expireIfNeededLocked(s, m.now()) {
		return nil
	}
	if s.att == nil || s.attID != conn.ID() {
		return nil
	}
	if seq > s.sentSeq {
		return errBadFrame("ack exceeds highest sent seq")
	}
	if seq <= s.ackedSeq {
		return nil
	}

	s.ackedSeq = seq
	m.releaseAckedFramesLocked(s, seq)

	if s.ended && s.ackedSeq >= s.endSeq {
		// 正常结束并确认：直接回收，不记墓碑（Attach 得 stream.not_found），
		// 也不发 StreamClosed 通知（插件已主动 end）。
		m.removeStreamLocked(s, false, false)
		return nil
	}
	s.broadcastLocked()
	return nil
}

// ---------------------------------------------------------------------------
// Ingest（client→server）
// ---------------------------------------------------------------------------

// Ingest 校验 client→server 帧的附着/方向/序号/窗口后入队，由每流 worker
// 串行交给 Applier。校验错误立即返回；apply 结果异步体现（成功发累计 ack，
// 失败不 ack 并关闭该流）。
//
// 序号规则：seq 必须等于 appliedSeq + 已入队帧数 + 1（严格递增、无缺口）；
// seq < 期望 视为重复（已应用或已入队），不重复入队、不重复 apply，并重发
// 当前累计 ack（appliedSeq==0 时不发）；seq > 期望（缺口/乱序）返回
// protocol.bad_frame；seq==0 返回 protocol.bad_frame。
func (m *Manager) Ingest(conn Attachment, f InFrame) error {
	if conn == nil {
		return errBadFrame("attachment is required")
	}
	if f.StreamID == "" {
		return errBadFrame("streamId is required")
	}
	if !validMode(f.Mode) {
		return errBadFrame("invalid or missing mode")
	}
	if len(f.Payload) > m.limits.MaxPayload {
		return errBadFrame("payload exceeds maxPayload")
	}
	if f.Seq == 0 {
		return errBadFrame("seq must start at 1")
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errManagerClosed()
	}
	s := m.streams[f.StreamID]
	if s == nil {
		_, tomb := m.tombstones[f.StreamID]
		m.mu.Unlock()
		if tomb {
			return errClosed("stream is closed or expired")
		}
		return errNotFound()
	}
	if m.expireIfNeededLocked(s, m.now()) {
		m.mu.Unlock()
		return errClosed("stream expired")
	}
	if s.direction != protocol.DirectionClientToServer {
		m.mu.Unlock()
		return errWrongDirection()
	}
	// 只接受当前附着连接送来的帧；旧连接/未附着连接不干扰新附着。
	if s.att == nil || s.attID != conn.ID() {
		m.mu.Unlock()
		return errClosed("stream is not attached to this connection")
	}
	if s.ended {
		m.mu.Unlock()
		return errClosed("stream has ended")
	}
	if m.applier == nil {
		m.mu.Unlock()
		return protocol.NewError("internal", "stream: applier is not configured", false)
	}

	expected := s.appliedSeq + uint64(len(s.inbound)) + 1
	if f.Seq < expected {
		// 重复帧（已应用或已入队但尚未应用）：忽略，不重复 apply；重发累计 ack。
		ackSeq := s.appliedSeq
		att := s.att
		sessionID := s.sessionID
		id := s.id
		m.mu.Unlock()
		if ackSeq > 0 {
			m.sendAck(att, sessionID, id, ackSeq)
		}
		return nil
	}
	if f.Seq > expected {
		m.mu.Unlock()
		return errBadFrame("unexpected stream seq (gap)")
	}
	if s.endQueued {
		m.mu.Unlock()
		return errClosed("end already queued")
	}

	n := len(f.Payload)
	if s.inboundBytes+n > s.windowBytes {
		m.mu.Unlock()
		return errQuota("inbound window exceeded")
	}
	if m.totalBytes+int64(n) > m.maxTotalBytes {
		m.mu.Unlock()
		return errQuota("total stream cache limit reached")
	}

	cp := make([]byte, n)
	copy(cp, f.Payload)
	f.Payload = cp
	f.StreamID = s.id
	s.inbound = append(s.inbound, f)
	s.inboundBytes += n
	m.totalBytes += int64(n)
	if f.Mode == protocol.ModeEnd {
		s.endQueued = true
		s.endSeq = f.Seq
	}
	s.broadcastLocked()
	m.mu.Unlock()
	return nil
}

// sendAck 编码并向 att 发送累计 ack；尽力而为（失败由客户端重发触发重试）。
func (m *Manager) sendAck(att Attachment, sessionID, streamID string, seq uint64) {
	if att == nil || seq == 0 {
		return
	}
	raw, err := protocol.Encode(protocol.Header{
		V:         protocol.ProtocolVersion,
		Kind:      protocol.KindAck,
		SessionID: sessionID,
		StreamID:  streamID,
		Seq:       seq,
	}, nil, m.limits)
	if err != nil {
		return
	}
	_ = att.Send(raw)
}

// runWorker 是每条 client→server 流的 apply 协程：同一时刻只 apply 一帧，
// 成功后推进 appliedSeq、发累计 ack；失败则不 ack 并关闭该流。
func (m *Manager) runWorker(s *stream) {
	defer m.wg.Done()
	for {
		m.mu.Lock()
		if s.closed || m.closed {
			m.mu.Unlock()
			return
		}
		if len(s.inbound) == 0 {
			ch := s.notify
			m.mu.Unlock()
			select {
			case <-ch:
			case <-s.done:
				return
			}
			continue
		}
		f := s.inbound[0]
		applier := m.applier
		ctx := s.ctx
		pluginID := s.pluginID
		id := s.id
		m.mu.Unlock()

		var err error
		if applier == nil {
			err = protocol.NewError("internal", "stream: applier is not configured", false)
		} else {
			err = applier.Apply(ctx, pluginID, id, f.Seq, f)
		}

		m.mu.Lock()
		if s.closed || m.closed {
			m.mu.Unlock()
			return
		}
		if err != nil {
			// 不 ack；停止该方向后续交付，标记失败并回收（墓碑 → attach 得 expired）。
			m.removeStreamLocked(s, true, true)
			m.mu.Unlock()
			return
		}
		if len(s.inbound) == 0 || s.inbound[0].Seq != f.Seq {
			m.mu.Unlock()
			return
		}
		n := len(f.Payload)
		s.inbound = s.inbound[1:]
		s.inboundBytes -= n
		m.totalBytes -= int64(n)
		if m.totalBytes < 0 {
			m.totalBytes = 0
		}
		s.appliedSeq = f.Seq
		if f.Mode == protocol.ModeEnd {
			s.ended = true
			s.endSeq = f.Seq
		}
		s.broadcastLocked()
		att := s.att
		sessionID := s.sessionID
		m.mu.Unlock()

		m.sendAck(att, sessionID, id, f.Seq)
	}
}

// ---------------------------------------------------------------------------
// 生命周期清理
// ---------------------------------------------------------------------------

// closeInstanceLocked 处理实例注销：
//   - server→client 未结束流：追加带 cause 的 end 帧并保留到 ack/过期；
//   - client→server 未结束流：停止接收并关闭（墓碑 + 通知）；
//   - 已正常结束的流：保留供游标恢复。
func (m *Manager) closeInstanceLocked(s *stream, cause *protocol.Error) {
	if s.direction == protocol.DirectionClientToServer {
		if s.ended {
			return
		}
		m.removeStreamLocked(s, true, true)
		return
	}
	if s.ended {
		return
	}
	m.appendEndLocked(s, cause)
}

// appendEndLocked 为 server→client 流追加一条 mode:"end" 帧（无 payload，
// 携带 cause），保留到被 ack 或过期。cause 编码失败时退化为
// capability.unavailable；仍失败则直接关闭该流并记墓碑（之后 Attach 得
// stream.expired），并尽力通知插件。
func (m *Manager) appendEndLocked(s *stream, cause *protocol.Error) {
	seq := s.nextSeq + 1
	encode := func(e *protocol.Error) ([]byte, error) {
		return protocol.Encode(protocol.Header{
			V:         protocol.ProtocolVersion,
			Kind:      protocol.KindFrame,
			SessionID: s.sessionID,
			StreamID:  s.id,
			Seq:       seq,
			Mode:      protocol.ModeEnd,
			Error:     e,
		}, nil, m.limits)
	}
	raw, err := encode(cause)
	if err != nil {
		fallback := protocol.NewError("capability.unavailable", "stream closed", false)
		raw, err = encode(fallback)
		if err != nil {
			// 无法把结束帧交给客户端：直接关闭并记墓碑，后续 Attach 得 stream.expired。
			m.removeStreamLocked(s, true, true)
			return
		}
	}
	s.nextSeq = seq
	s.frames = append(s.frames, &outFrame{seq: seq, payloadLen: 0, raw: raw})
	s.ended = true
	s.endSeq = seq
	s.broadcastLocked()
}

// CloseInstance 在实例注销时清理其流。instanceID 为空时不匹配任何实例流
// （无实例流由 ClosePlugin 统一处理）。
func (m *Manager) CloseInstance(pluginID, instanceID string, cause error) {
	if pluginID == "" || instanceID == "" {
		return
	}
	pe := normalizeCause(cause)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	for _, s := range m.streams {
		if s.pluginID != pluginID || s.instanceID != instanceID {
			continue
		}
		m.closeInstanceLocked(s, pe)
	}
}

// ClosePlugin 在插件崩溃/断开/退出时清理该插件的全部流（含无实例流）。
// server→client 未结束流补发带 cause 的 end；client→server 未结束流关闭；
// 已正常结束的流继续保留到 ack/过期，供游标恢复。
func (m *Manager) ClosePlugin(pluginID string, cause error) {
	if pluginID == "" {
		return
	}
	pe := normalizeCause(cause)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	for _, s := range m.streams {
		if s.pluginID != pluginID {
			continue
		}
		m.closeInstanceLocked(s, pe)
	}
}

// Close 关闭流管理器：停止后台协程、取消在途 apply 的上下文、清理全部流与
// 等待者，并等待管理器启动的 goroutine 退出。幂等；并发调用会等待第一次
// 关闭完成。Close 不会向 Notifier 发送关闭通知，也不等待已在执行的
// Notifier.StreamClosed（它由独立 goroutine 调用）；这保证慢 Notifier 不会
// 卡住关闭流程。
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		done := m.closeDone
		m.mu.Unlock()
		<-done
		return nil
	}
	m.closed = true
	m.cancel()
	for _, s := range m.streams {
		m.removeStreamLocked(s, false, false)
	}
	m.streams = make(map[string]*stream)
	m.tombstones = make(map[string]struct{})
	m.tombstoneOrder = nil
	m.totalBytes = 0
	close(m.done)
	m.mu.Unlock()

	m.wg.Wait()

	m.mu.Lock()
	close(m.closeDone)
	m.mu.Unlock()
	return nil
}
