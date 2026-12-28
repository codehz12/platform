package fs

import (
	"context"
	"os"
	"sync"
	"time"

	"platform/pkg/pluginkit"
)

type uploadStatus int

const (
	uploadStatusActive uploadStatus = iota
	uploadStatusEnded
	uploadStatusCommitted
	uploadStatusCanceled
	uploadStatusFailed
)

// uploadState 保存一次上传的临时文件与状态机。
// opMu 串行化同一上传的操作（Apply/提交/取消/恢复/过期）；可变字段由 plugin.mu 保护，
// 锁顺序为 opMu → plugin.mu（或先短暂持有 plugin.mu 查映射，释放后再取 opMu）。
type uploadState struct {
	opMu sync.Mutex

	instance     *fsInstance
	id           string
	normPath     string
	resolvedPath string
	size         int64
	sha256       string
	overwrite    bool
	tempRel      string
	defaultPerm  os.FileMode
	offset       int64
	status       uploadStatus
	failErr      *fsError
	lastActivity time.Time
	streamID     string

	// 已提交 tombstone 的缓存结果（幂等重复提交）。
	commitPath    string
	commitSize    int64
	commitMtimeMs int64
}

func (p *plugin) detachStreamLocked(st *uploadState) {
	if st.streamID != "" {
		if p.uploadsByStream[st.streamID] == st {
			delete(p.uploadsByStream, st.streamID)
		}
		st.streamID = ""
	}
}

func (p *plugin) removeUploadLocked(st *uploadState) {
	if p.uploads[st.id] == st {
		delete(p.uploads, st.id)
	}
	p.detachStreamLocked(st)
}

// failUploadLocked 把上传标为失败并摘除流映射；返回待删除的临时文件相对路径。
func (p *plugin) failUploadLocked(st *uploadState, fe *fsError) string {
	st.status = uploadStatusFailed
	st.failErr = fe
	temp := st.tempRel
	st.tempRel = ""
	p.detachStreamLocked(st)
	st.lastActivity = p.now()
	return temp
}

// purgeExpired 清理超过空闲保留期的上传与已提交 tombstone。不持有 plugin.mu 等待 opMu。
func (p *plugin) purgeExpired(now time.Time) {
	p.mu.Lock()
	var candidates []*uploadState
	for _, st := range p.uploads {
		if !now.Before(st.lastActivity.Add(p.uploadTTL)) {
			candidates = append(candidates, st)
		}
	}
	p.mu.Unlock()
	for _, st := range candidates {
		p.expireUploadIfDue(st)
	}
}

func (p *plugin) expireUploadIfDue(st *uploadState) {
	st.opMu.Lock()
	p.mu.Lock()
	now := p.now()
	if p.uploads[st.id] != st || now.Before(st.lastActivity.Add(p.uploadTTL)) {
		p.mu.Unlock()
		st.opMu.Unlock()
		return
	}
	temp := st.tempRel
	p.removeUploadLocked(st)
	st.status = uploadStatusCanceled
	st.tempRel = ""
	p.mu.Unlock()
	st.opMu.Unlock()
	if temp != "" {
		_ = st.instance.root.Remove(rootName(temp))
	}
}

func (p *plugin) handleUpload(ctx context.Context, inst *fsInstance, params map[string]any) (pluginkit.Result, error) {
	norm, err := paramPath(params, "path")
	if err != nil {
		return pluginkit.Result{}, err
	}
	size, err := paramRequiredInt64(params, "size")
	if err != nil {
		return pluginkit.Result{}, err
	}
	if size < 0 {
		return pluginkit.Result{}, errInvalidArgument()
	}
	sha := ""
	if s, present, ok := paramOptString(params, "sha256"); !ok {
		return pluginkit.Result{}, errInvalidArgument()
	} else if present {
		if !isValidSHA256Hex(s) {
			return pluginkit.Result{}, errInvalidArgument()
		}
		sha = s
	}
	overwrite, err := paramBool(params, "overwrite", false)
	if err != nil {
		return pluginkit.Result{}, err
	}
	uploadID := ""
	hasUploadID := false
	if s, present, ok := paramOptString(params, "uploadId"); !ok {
		return pluginkit.Result{}, errInvalidArgument()
	} else if present {
		uploadID = s
		hasUploadID = true
	}
	if norm == "" {
		// 根是一个已存在的目录；upload 的目标必须是普通文件（paths.md 根规则）。
		return pluginkit.Result{}, errIsDir()
	}
	p.purgeExpired(p.now())
	if hasUploadID {
		return p.resumeUpload(ctx, inst, norm, size, sha, overwrite, uploadID)
	}

	resolved, terr := p.resolveAndCheckTarget(inst.root, norm, overwrite)
	if terr != nil {
		return pluginkit.Result{}, terr
	}
	tempRel, f, defaultPerm, cerr := p.createTempFile(inst.root, relParent(resolved), true)
	if cerr != nil {
		return pluginkit.Result{}, cerr
	}
	tempCleanup := true
	defer func() {
		if tempCleanup {
			_ = inst.root.Remove(rootName(tempRel))
		}
	}()
	if clerr := f.Close(); clerr != nil {
		return pluginkit.Result{}, mapOSError(clerr)
	}
	var id string
	for attempt := 0; attempt < 8; attempt++ {
		cand, rerr := randomID("up-", 12)
		if rerr != nil {
			return pluginkit.Result{}, errIO()
		}
		p.mu.Lock()
		_, exists := p.uploads[cand]
		p.mu.Unlock()
		if !exists {
			id = cand
			break
		}
	}
	if id == "" {
		return pluginkit.Result{}, errIO()
	}
	streamID, serr := p.host.StreamOpen(ctx, pluginkit.StreamSpec{
		Capability:     pluginCapability,
		InstanceID:     inst.instanceID,
		Direction:      pluginkit.Direction("client->server"),
		Content:        "fs.chunk",
		RetentionBytes: uploadRetention,
	})
	if serr != nil {
		return pluginkit.Result{}, serr
	}
	st := &uploadState{
		instance:     inst,
		id:           id,
		normPath:     norm,
		resolvedPath: resolved,
		size:         size,
		sha256:       sha,
		overwrite:    overwrite,
		tempRel:      tempRel,
		defaultPerm:  defaultPerm,
		offset:       0,
		status:       uploadStatusActive,
		lastActivity: p.now(),
		streamID:     streamID,
	}
	p.mu.Lock()
	p.uploads[id] = st
	p.uploadsByStream[streamID] = st
	p.mu.Unlock()
	tempCleanup = false

	result := map[string]any{
		"uploadId": id,
		"path":     norm,
		"offset":   int64(0),
		"size":     size,
		"streams": map[string]any{
			"data": streamDescriptor(streamID, "client->server", "fs.chunk"),
		},
	}
	return pluginkit.Result{Result: result}, nil
}

func (p *plugin) resumeUpload(ctx context.Context, inst *fsInstance, norm string, size int64, sha string, overwrite bool, uploadID string) (pluginkit.Result, error) {
	p.mu.Lock()
	st := p.uploads[uploadID]
	p.mu.Unlock()
	if st == nil || st.instance != inst {
		return pluginkit.Result{}, errUploadNotFound()
	}
	st.opMu.Lock()
	defer st.opMu.Unlock()
	p.mu.Lock()
	if p.uploads[uploadID] != st {
		p.mu.Unlock()
		return pluginkit.Result{}, errUploadNotFound()
	}
	now := p.now()
	if !now.Before(st.lastActivity.Add(p.uploadTTL)) {
		temp := st.tempRel
		p.removeUploadLocked(st)
		st.status = uploadStatusCanceled
		st.tempRel = ""
		p.mu.Unlock()
		if temp != "" {
			_ = inst.root.Remove(rootName(temp))
		}
		return pluginkit.Result{}, errUploadNotFound()
	}
	switch st.status {
	case uploadStatusCommitted, uploadStatusCanceled:
		p.mu.Unlock()
		return pluginkit.Result{}, errUploadNotFound()
	case uploadStatusFailed:
		fe := st.failErr
		p.mu.Unlock()
		if fe != nil {
			return pluginkit.Result{}, fe
		}
		return pluginkit.Result{}, errUploadNotFound()
	}
	if st.normPath != norm || st.size != size || st.sha256 != sha || st.overwrite != overwrite {
		p.mu.Unlock()
		return pluginkit.Result{}, errUploadMismatch()
	}
	oldStream := st.streamID
	pathSnap := st.normPath
	sizeSnap := st.size
	p.mu.Unlock()

	streamID, serr := p.host.StreamOpen(ctx, pluginkit.StreamSpec{
		Capability:     pluginCapability,
		InstanceID:     inst.instanceID,
		Direction:      pluginkit.Direction("client->server"),
		Content:        "fs.chunk",
		RetentionBytes: uploadRetention,
	})
	if serr != nil {
		return pluginkit.Result{}, serr
	}
	p.mu.Lock()
	if oldStream != "" && p.uploadsByStream[oldStream] == st {
		delete(p.uploadsByStream, oldStream)
	}
	st.streamID = streamID
	st.status = uploadStatusActive
	st.lastActivity = p.now()
	offset := st.offset
	p.uploadsByStream[streamID] = st
	p.mu.Unlock()

	result := map[string]any{
		"uploadId": uploadID,
		"path":     pathSnap,
		"offset":   offset,
		"size":     sizeSnap,
		"streams": map[string]any{
			"data": streamDescriptor(streamID, "client->server", "fs.chunk"),
		},
	}
	return pluginkit.Result{Result: result}, nil
}

func (p *plugin) handleUploadCommit(inst *fsInstance, params map[string]any) (pluginkit.Result, error) {
	uploadID, err := paramRequiredString(params, "uploadId")
	if err != nil {
		return pluginkit.Result{}, err
	}
	p.purgeExpired(p.now())
	if uploadID == "" {
		return pluginkit.Result{}, errUploadNotFound()
	}
	p.mu.Lock()
	st := p.uploads[uploadID]
	p.mu.Unlock()
	if st == nil || st.instance != inst {
		return pluginkit.Result{}, errUploadNotFound()
	}
	st.opMu.Lock()
	defer st.opMu.Unlock()
	p.mu.Lock()
	if p.uploads[uploadID] != st {
		p.mu.Unlock()
		return pluginkit.Result{}, errUploadNotFound()
	}
	now := p.now()
	if !now.Before(st.lastActivity.Add(p.uploadTTL)) {
		temp := st.tempRel
		p.removeUploadLocked(st)
		st.status = uploadStatusCanceled
		st.tempRel = ""
		p.mu.Unlock()
		if temp != "" {
			_ = st.instance.root.Remove(rootName(temp))
		}
		return pluginkit.Result{}, errUploadNotFound()
	}
	switch st.status {
	case uploadStatusCommitted:
		result := map[string]any{
			"path":    st.commitPath,
			"size":    st.commitSize,
			"mtimeMs": st.commitMtimeMs,
		}
		p.mu.Unlock()
		return pluginkit.Result{Result: result}, nil
	case uploadStatusCanceled:
		p.mu.Unlock()
		return pluginkit.Result{}, errUploadNotFound()
	case uploadStatusFailed:
		fe := st.failErr
		st.lastActivity = p.now()
		p.mu.Unlock()
		if fe == nil {
			return pluginkit.Result{}, errUploadNotFound()
		}
		return pluginkit.Result{}, fe
	}
	if st.offset != st.size {
		st.lastActivity = p.now()
		p.mu.Unlock()
		return pluginkit.Result{}, errSizeMismatch()
	}
	tempRel := st.tempRel
	sha := st.sha256
	normPath := st.normPath
	size := st.size
	overwrite := st.overwrite
	defaultPerm := st.defaultPerm
	p.mu.Unlock()

	if tempRel == "" {
		p.mu.Lock()
		if p.uploads[uploadID] == st {
			st.lastActivity = p.now()
		}
		p.mu.Unlock()
		return pluginkit.Result{}, errIO()
	}
	if sha != "" {
		got, herr := p.hashRootFile(st.instance.root, tempRel)
		if herr != nil {
			p.mu.Lock()
			if p.uploads[uploadID] == st {
				st.lastActivity = p.now()
			}
			p.mu.Unlock()
			return pluginkit.Result{}, errIO()
		}
		if got != sha {
			p.mu.Lock()
			if p.uploads[uploadID] == st {
				st.status = uploadStatusFailed
				st.failErr = errHashMismatch()
				st.tempRel = ""
				p.detachStreamLocked(st)
				st.lastActivity = p.now()
			}
			p.mu.Unlock()
			_ = st.instance.root.Remove(rootName(tempRel))
			return pluginkit.Result{}, errHashMismatch()
		}
	}

	resolved, verr := p.resolveAndCheckTarget(st.instance.root, normPath, overwrite)
	if verr != nil {
		p.mu.Lock()
		if p.uploads[uploadID] == st {
			st.lastActivity = p.now()
		}
		p.mu.Unlock()
		return pluginkit.Result{}, verr
	}
	p.mu.Lock()
	if p.uploads[uploadID] == st {
		st.resolvedPath = resolved
	}
	p.mu.Unlock()
	tfi, cerr := p.chmodAndStat(st.instance.root, tempRel, defaultPerm)
	if cerr != nil {
		p.mu.Lock()
		if p.uploads[uploadID] == st {
			st.lastActivity = p.now()
		}
		p.mu.Unlock()
		return pluginkit.Result{}, cerr
	}
	if rerr := p.renameAt(st.instance.root, tempRel, resolved); rerr != nil {
		p.mu.Lock()
		if p.uploads[uploadID] == st {
			st.lastActivity = p.now()
		}
		p.mu.Unlock()
		return pluginkit.Result{}, mapWriteTargetError(rerr)
	}
	mtimeMs := tfi.ModTime().UnixMilli()

	p.mu.Lock()
	if p.uploads[uploadID] == st {
		st.status = uploadStatusCommitted
		st.tempRel = ""
		st.commitPath = normPath
		st.commitSize = size
		st.commitMtimeMs = mtimeMs
		p.detachStreamLocked(st)
		st.lastActivity = p.now()
	}
	p.mu.Unlock()
	result := map[string]any{
		"path":    normPath,
		"size":    size,
		"mtimeMs": mtimeMs,
	}
	return pluginkit.Result{Result: result}, nil
}

func (p *plugin) handleUploadCancel(inst *fsInstance, params map[string]any) (pluginkit.Result, error) {
	uploadID, err := paramRequiredString(params, "uploadId")
	if err != nil {
		return pluginkit.Result{}, err
	}
	p.purgeExpired(p.now())
	if uploadID == "" {
		return pluginkit.Result{}, errUploadNotFound()
	}
	p.mu.Lock()
	st := p.uploads[uploadID]
	p.mu.Unlock()
	if st == nil || st.instance != inst {
		return pluginkit.Result{}, errUploadNotFound()
	}
	st.opMu.Lock()
	defer st.opMu.Unlock()
	p.mu.Lock()
	if p.uploads[uploadID] != st {
		p.mu.Unlock()
		return pluginkit.Result{}, errUploadNotFound()
	}
	if st.status == uploadStatusCommitted {
		p.mu.Unlock()
		return pluginkit.Result{}, errUploadNotFound()
	}
	temp := st.tempRel
	p.removeUploadLocked(st)
	st.status = uploadStatusCanceled
	st.tempRel = ""
	p.mu.Unlock()
	if temp != "" {
		_ = st.instance.root.Remove(rootName(temp))
	}
	return pluginkit.Result{Result: map[string]any{}}, nil
}

// Apply 应用一条 client->server 上传流帧（plugin.stream.apply）。
func (p *plugin) Apply(ctx context.Context, frame pluginkit.ApplyFrame) error {
	if err := p.acquireOp(); err != nil {
		return err
	}
	defer p.releaseOp()

	p.mu.Lock()
	st := p.uploadsByStream[frame.StreamID]
	p.mu.Unlock()
	if st == nil {
		return errStreamNotFound()
	}
	st.opMu.Lock()
	defer st.opMu.Unlock()

	p.mu.Lock()
	if p.uploads[st.id] != st || p.uploadsByStream[frame.StreamID] != st || st.streamID != frame.StreamID {
		p.mu.Unlock()
		return errStreamNotFound()
	}
	now := p.now()
	if !now.Before(st.lastActivity.Add(p.uploadTTL)) {
		temp := st.tempRel
		p.removeUploadLocked(st)
		st.status = uploadStatusCanceled
		st.tempRel = ""
		p.mu.Unlock()
		if temp != "" {
			_ = st.instance.root.Remove(rootName(temp))
		}
		return errUploadNotFound()
	}
	if st.status != uploadStatusActive {
		p.mu.Unlock()
		return errStreamNotFound()
	}

	switch frame.Mode {
	case pluginkit.Mode("delta"):
		offset := st.offset
		size := st.size
		tempRel := st.tempRel
		if int64(len(frame.Payload)) > size-offset {
			temp := p.failUploadLocked(st, errSizeMismatch())
			p.mu.Unlock()
			if temp != "" {
				_ = st.instance.root.Remove(rootName(temp))
			}
			return errSizeMismatch()
		}
		if frame.Digest != "" && sha256Hex(frame.Payload) != frame.Digest {
			temp := p.failUploadLocked(st, errHashMismatch())
			p.mu.Unlock()
			if temp != "" {
				_ = st.instance.root.Remove(rootName(temp))
			}
			return errHashMismatch()
		}
		p.mu.Unlock()
		if len(frame.Payload) > 0 {
			f, oerr := st.instance.root.OpenFile(rootName(tempRel), os.O_WRONLY, 0)
			if oerr != nil {
				p.mu.Lock()
				temp := p.failUploadLocked(st, errIO())
				p.mu.Unlock()
				if temp != "" {
					_ = st.instance.root.Remove(rootName(temp))
				}
				return errIO()
			}
			werr := writeAllAt(f, frame.Payload, offset)
			cerr := f.Close()
			if werr == nil {
				werr = cerr
			}
			if werr != nil {
				p.mu.Lock()
				temp := p.failUploadLocked(st, errIO())
				p.mu.Unlock()
				if temp != "" {
					_ = st.instance.root.Remove(rootName(temp))
				}
				return errIO()
			}
		}
		p.mu.Lock()
		if p.uploads[st.id] == st && st.status == uploadStatusActive && st.streamID == frame.StreamID {
			st.offset = offset + int64(len(frame.Payload))
			st.lastActivity = p.now()
		}
		p.mu.Unlock()
		return nil
	case pluginkit.Mode("end"):
		if len(frame.Payload) != 0 {
			p.mu.Unlock()
			return errInvalidArgumentMsg("end frame must have empty payload")
		}
		st.status = uploadStatusEnded
		st.lastActivity = p.now()
		p.detachStreamLocked(st)
		p.mu.Unlock()
		return nil
	default:
		p.mu.Unlock()
		return errInvalidArgumentMsg("unsupported upload frame mode")
	}
}
