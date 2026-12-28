package fs

import (
	"context"
	"errors"
	"io"
	"os"

	"platform/pkg/pluginkit"
)

type downloadTask struct {
	cancel   context.CancelFunc
	streamID string
}

func streamDescriptor(streamID, direction, content string) map[string]any {
	return map[string]any{
		"streamId":  streamID,
		"direction": direction,
		"content":   content,
		"ack":       "cumulative",
	}
}

func (p *plugin) handleDownload(ctx context.Context, inst *fsInstance, params map[string]any) (pluginkit.Result, error) {
	offset := int64(0)
	if v, present, ok := paramOptInt64(params, "offset"); !ok {
		return pluginkit.Result{}, errInvalidArgument()
	} else if present {
		offset = v
	}
	if offset < 0 {
		return pluginkit.Result{}, errInvalidArgument()
	}
	norm, err := paramPath(params, "path")
	if err != nil {
		return pluginkit.Result{}, err
	}
	f, fi, oerr := p.openRegularForRead(inst.root, norm)
	if oerr != nil {
		return pluginkit.Result{}, oerr
	}
	size := fi.Size()
	mtimeMs := fi.ModTime().UnixMilli()
	if offset > size {
		_ = f.Close()
		return pluginkit.Result{}, errInvalidArgument()
	}
	streamID, serr := p.host.StreamOpen(ctx, pluginkit.StreamSpec{
		Capability:     pluginCapability,
		InstanceID:     inst.instanceID,
		Direction:      pluginkit.Direction("server->client"),
		Content:        "fs.chunk",
		RetentionBytes: uploadRetention,
	})
	if serr != nil {
		_ = f.Close()
		return pluginkit.Result{}, serr
	}
	taskCtx, cancel := context.WithCancel(p.baseCtx)
	task := &downloadTask{cancel: cancel, streamID: streamID}
	p.mu.Lock()
	p.downloads[streamID] = task
	p.mu.Unlock()
	p.dlWg.Add(1)
	go p.runDownload(taskCtx, streamID, f, offset, size)

	result := map[string]any{
		"path":    norm,
		"size":    size,
		"mtimeMs": mtimeMs,
		"streams": map[string]any{
			"data": streamDescriptor(streamID, "server->client", "fs.chunk"),
		},
	}
	return pluginkit.Result{Result: result}, nil
}

func (p *plugin) endDownloadTask(streamID string) {
	p.mu.Lock()
	if t, ok := p.downloads[streamID]; ok {
		delete(p.downloads, streamID)
		t.cancel()
	}
	p.mu.Unlock()
}

func (p *plugin) runDownload(ctx context.Context, streamID string, f *os.File, offset, size int64) {
	defer p.dlWg.Done()
	defer f.Close()
	defer p.endDownloadTask(streamID)

	sendEnd := func(endErr *pluginkit.Error) {
		if ctx.Err() != nil {
			return
		}
		req := pluginkit.WriteRequest{
			StreamID: streamID,
			Mode:     pluginkit.Mode("end"),
			Content:  "fs.chunk",
			Error:    endErr,
		}
		_, _ = p.host.StreamWrite(ctx, req)
	}
	sendReadError := func() {
		sendEnd(&pluginkit.Error{Code: codeIO, Message: "read failed", Retryable: false})
	}

	pos := offset
	for pos < size {
		if ctx.Err() != nil {
			return
		}
		want := size - pos
		if want > int64(downloadChunkSize) {
			want = int64(downloadChunkSize)
		}
		buf := make([]byte, int(want))
		n, rerr := f.ReadAt(buf, pos)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			if ctx.Err() != nil {
				return
			}
			sendReadError()
			return
		}
		if n > 0 {
			payload := buf[:n]
			_, werr := p.host.StreamWrite(ctx, pluginkit.WriteRequest{
				StreamID: streamID,
				Mode:     pluginkit.Mode("delta"),
				Content:  "fs.chunk",
				Digest:   sha256Hex(payload),
				Payload:  payload,
			})
			if werr != nil {
				// 流过期/关闭/背压失败或取消：停止发送并释放文件。
				return
			}
			pos += int64(n)
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if n == 0 {
			break
		}
	}
	sendEnd(nil)
}
