package fs

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"

	"platform/pkg/pluginkit"
)

// listCursor 是 list 的不透明分页游标：绑定实例与规范化路径，记录上一页最后名称。
type listCursor struct {
	V          int    `json:"v"`
	InstanceID string `json:"i"`
	Path       string `json:"p"`
	After      string `json:"a"`
}

func encodeListCursor(instanceID, normPath, after string) string {
	raw, _ := json.Marshal(listCursor{V: 1, InstanceID: instanceID, Path: normPath, After: after})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeListCursor(token, instanceID, normPath string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", errInvalidCursor()
	}
	var cur listCursor
	if err := json.Unmarshal(raw, &cur); err != nil {
		return "", errInvalidCursor()
	}
	if cur.V != 1 || cur.InstanceID != instanceID || cur.Path != normPath || cur.After == "" {
		return "", errInvalidCursor()
	}
	return cur.After, nil
}

func kindOf(mode os.FileMode) string {
	switch {
	case mode.IsRegular():
		return "file"
	case mode.IsDir():
		return "dir"
	case mode&os.ModeSymlink != 0:
		return "symlink"
	default:
		return "other"
	}
}

func (p *plugin) handleList(inst *fsInstance, params map[string]any) (pluginkit.Result, error) {
	limit := int64(listDefaultLimit)
	if v, present, ok := paramOptInt64(params, "limit"); !ok {
		return pluginkit.Result{}, errInvalidArgument()
	} else if present {
		limit = v
	}
	if limit < 1 || limit > listMaxLimit {
		return pluginkit.Result{}, errInvalidArgument()
	}
	norm, err := paramPath(params, "path")
	if err != nil {
		return pluginkit.Result{}, err
	}
	var after string
	if v, present, ok := paramOptString(params, "cursor"); !ok {
		return pluginkit.Result{}, errInvalidCursor()
	} else if present {
		decoded, derr := decodeListCursor(v, inst.instanceID, norm)
		if derr != nil {
			return pluginkit.Result{}, derr
		}
		after = decoded
	}

	info, lerr := inst.root.Lstat(rootName(norm))
	if lerr != nil {
		return pluginkit.Result{}, mapOSError(lerr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return pluginkit.Result{}, errNotDir()
	}
	if !info.IsDir() {
		return pluginkit.Result{}, errNotDir()
	}
	dir, oerr := inst.root.Open(rootName(norm))
	if oerr != nil {
		return pluginkit.Result{}, mapOSError(oerr)
	}
	names, rerr := dir.Readdirnames(-1)
	cerr := dir.Close()
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return pluginkit.Result{}, mapOSError(rerr)
	}
	if cerr != nil {
		return pluginkit.Result{}, mapOSError(cerr)
	}

	entries := make([]map[string]any, 0, len(names))
	for _, name := range names {
		if strings.HasPrefix(name, reservedPrefix) {
			continue
		}
		child := joinRoot(norm, name)
		fi, serr := inst.root.Lstat(rootName(child))
		if serr != nil {
			if errors.Is(serr, syscall.ENOENT) {
				// 分页不是快照：条目在 readdir 后被删除则跳过。
				continue
			}
			return pluginkit.Result{}, mapOSError(serr)
		}
		obj := map[string]any{
			"name":    name,
			"kind":    kindOf(fi.Mode()),
			"mtimeMs": fi.ModTime().UnixMilli(),
		}
		if fi.Mode().IsRegular() {
			obj["size"] = fi.Size()
		}
		entries = append(entries, obj)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i]["name"].(string) < entries[j]["name"].(string)
	})

	start := 0
	if after != "" {
		start = sort.Search(len(entries), func(i int) bool {
			return entries[i]["name"].(string) > after
		})
	}
	end := start + int(limit)
	if end > len(entries) {
		end = len(entries)
	}
	page := entries[start:end]
	pageOut := make([]map[string]any, len(page))
	copy(pageOut, page)
	result := map[string]any{
		"path":       norm,
		"entries":    pageOut,
		"nextCursor": nil,
	}
	if end < len(entries) && len(page) > 0 {
		last := page[len(page)-1]["name"].(string)
		result["nextCursor"] = encodeListCursor(inst.instanceID, norm, last)
	}
	return pluginkit.Result{Result: result}, nil
}

func (p *plugin) handleStat(inst *fsInstance, params map[string]any) (pluginkit.Result, error) {
	norm, err := paramPath(params, "path")
	if err != nil {
		return pluginkit.Result{}, err
	}
	fi, serr := inst.root.Stat(rootName(norm))
	if serr != nil {
		return pluginkit.Result{}, mapOSError(serr)
	}
	kind := "other"
	switch {
	case fi.Mode().IsRegular():
		kind = "file"
	case fi.IsDir():
		kind = "dir"
	}
	result := map[string]any{
		"path":    norm,
		"kind":    kind,
		"mtimeMs": fi.ModTime().UnixMilli(),
	}
	if fi.Mode().IsRegular() {
		result["size"] = fi.Size()
	}
	return pluginkit.Result{Result: result}, nil
}

func (p *plugin) handleRead(inst *fsInstance, params map[string]any) (pluginkit.Result, error) {
	offset := int64(0)
	if v, present, ok := paramOptInt64(params, "offset"); !ok {
		return pluginkit.Result{}, errInvalidArgument()
	} else if present {
		offset = v
	}
	limit := int64(maxPayload)
	if v, present, ok := paramOptInt64(params, "limit"); !ok {
		return pluginkit.Result{}, errInvalidArgument()
	} else if present {
		limit = v
	}
	if offset < 0 || limit < 0 {
		return pluginkit.Result{}, errInvalidArgument()
	}
	if limit > maxPayload {
		limit = maxPayload
	}
	norm, err := paramPath(params, "path")
	if err != nil {
		return pluginkit.Result{}, err
	}
	f, fi, oerr := p.openRegularForRead(inst.root, norm)
	if oerr != nil {
		return pluginkit.Result{}, oerr
	}
	defer f.Close()
	size := fi.Size()
	result := map[string]any{
		"path":    norm,
		"size":    size,
		"mtimeMs": fi.ModTime().UnixMilli(),
		"offset":  offset,
	}
	if offset >= size || limit == 0 {
		return pluginkit.Result{Result: result}, nil
	}
	want := size - offset
	if want > limit {
		want = limit
	}
	buf := make([]byte, int(want))
	n, rerr := f.ReadAt(buf, offset)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return pluginkit.Result{}, mapOSError(rerr)
	}
	if n < 0 {
		n = 0
	}
	return pluginkit.Result{Result: result, Payload: buf[:n]}, nil
}

func (p *plugin) handleWrite(inst *fsInstance, params map[string]any, payload []byte) (pluginkit.Result, error) {
	overwrite, err := paramBool(params, "overwrite", true)
	if err != nil {
		return pluginkit.Result{}, err
	}
	norm, err := paramPath(params, "path")
	if err != nil {
		return pluginkit.Result{}, err
	}
	if len(payload) > maxPayload {
		return pluginkit.Result{}, errTooLarge()
	}
	resolved, rerr := p.resolveAndCheckTarget(inst.root, norm, overwrite)
	if rerr != nil {
		return pluginkit.Result{}, rerr
	}
	parent := relParent(resolved)
	tempRel, f, _, cerr := p.createTempFile(inst.root, parent, false)
	if cerr != nil {
		return pluginkit.Result{}, cerr
	}
	closed := false
	committed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		if !committed {
			_ = inst.root.Remove(rootName(tempRel))
		}
	}()
	if werr := writeAll(f, payload); werr != nil {
		return pluginkit.Result{}, mapOSError(werr)
	}
	fi, serr := f.Stat()
	if serr != nil {
		return pluginkit.Result{}, mapOSError(serr)
	}
	if clerr := f.Close(); clerr != nil {
		closed = true
		return pluginkit.Result{}, mapOSError(clerr)
	}
	closed = true
	if rerr := p.renameAt(inst.root, tempRel, resolved); rerr != nil {
		return pluginkit.Result{}, mapWriteTargetError(rerr)
	}
	committed = true
	return pluginkit.Result{Result: map[string]any{
		"path":    norm,
		"size":    fi.Size(),
		"mtimeMs": fi.ModTime().UnixMilli(),
	}}, nil
}

func (p *plugin) handleMkdir(inst *fsInstance, params map[string]any) (pluginkit.Result, error) {
	norm, err := paramPath(params, "path")
	if err != nil {
		return pluginkit.Result{}, err
	}
	if norm == "" {
		// 根是已存在目录：mkdir 根按 paths.md 返回 fs.exists。
		return pluginkit.Result{}, errExists()
	}
	_, lerr := inst.root.Lstat(rootName(norm))
	if lerr == nil {
		return pluginkit.Result{}, errExists()
	}
	if !errors.Is(lerr, syscall.ENOENT) {
		return pluginkit.Result{}, mapOSError(lerr)
	}
	parent := relParent(norm)
	pfi, perr := inst.root.Stat(rootName(parent))
	if perr != nil {
		return pluginkit.Result{}, mapOSError(perr)
	}
	if !pfi.IsDir() {
		return pluginkit.Result{}, errNotDir()
	}
	if merr := inst.root.Mkdir(rootName(norm), 0777); merr != nil {
		if errors.Is(merr, syscall.EEXIST) {
			return pluginkit.Result{}, errExists()
		}
		return pluginkit.Result{}, mapOSError(merr)
	}
	return pluginkit.Result{Result: map[string]any{}}, nil
}

func (p *plugin) handleRename(inst *fsInstance, params map[string]any) (pluginkit.Result, error) {
	overwrite, err := paramBool(params, "overwrite", false)
	if err != nil {
		return pluginkit.Result{}, err
	}
	from, err := paramPath(params, "from")
	if err != nil {
		return pluginkit.Result{}, err
	}
	to, err := paramPath(params, "to")
	if err != nil {
		return pluginkit.Result{}, err
	}
	if from == "" || to == "" {
		return pluginkit.Result{}, errInvalidPath()
	}
	srcInfo, lerr := inst.root.Lstat(rootName(from))
	if lerr != nil {
		return pluginkit.Result{}, mapOSError(lerr)
	}
	dstInfo, derr := inst.root.Lstat(rootName(to))
	targetExists := false
	if derr == nil {
		targetExists = true
	} else if errors.Is(derr, syscall.ENOENT) {
		parent := relParent(to)
		pfi, perr := inst.root.Stat(rootName(parent))
		if perr != nil {
			return pluginkit.Result{}, mapOSError(perr)
		}
		if !pfi.IsDir() {
			return pluginkit.Result{}, errNotDir()
		}
	} else {
		return pluginkit.Result{}, mapOSError(derr)
	}

	if targetExists {
		if !overwrite {
			return pluginkit.Result{}, errExists()
		}
		if from == to {
			return pluginkit.Result{Result: map[string]any{}}, nil
		}
		srcDir := srcInfo.IsDir()
		dstDir := dstInfo.IsDir()
		if srcDir != dstDir {
			return pluginkit.Result{}, errConflict()
		}
		if srcDir {
			empty, eerr := p.dirIsEmpty(inst.root, to)
			if eerr != nil {
				return pluginkit.Result{}, eerr
			}
			if !empty {
				return pluginkit.Result{}, errConflict()
			}
		}
	}
	if rerr := p.renameAt(inst.root, from, to); rerr != nil {
		return pluginkit.Result{}, mapRenameError(rerr, overwrite)
	}
	return pluginkit.Result{Result: map[string]any{}}, nil
}

func (p *plugin) handleRemove(inst *fsInstance, params map[string]any) (pluginkit.Result, error) {
	recursive, err := paramBool(params, "recursive", false)
	if err != nil {
		return pluginkit.Result{}, err
	}
	norm, err := paramPath(params, "path")
	if err != nil {
		return pluginkit.Result{}, err
	}
	if norm == "" {
		return pluginkit.Result{}, errInvalidPath()
	}
	fi, lerr := inst.root.Lstat(rootName(norm))
	if lerr != nil {
		return pluginkit.Result{}, mapOSError(lerr)
	}
	if fi.IsDir() {
		if recursive {
			if rerr := p.removeAllAt(inst.root, norm); rerr != nil {
				return pluginkit.Result{}, mapOSError(rerr)
			}
			return pluginkit.Result{Result: map[string]any{}}, nil
		}
		empty, eerr := p.dirIsEmpty(inst.root, norm)
		if eerr != nil {
			return pluginkit.Result{}, eerr
		}
		if !empty {
			return pluginkit.Result{}, errNotEmpty()
		}
		if rerr := inst.root.Remove(rootName(norm)); rerr != nil {
			if errors.Is(rerr, syscall.ENOTEMPTY) || errors.Is(rerr, syscall.EEXIST) {
				return pluginkit.Result{}, errNotEmpty()
			}
			return pluginkit.Result{}, mapOSError(rerr)
		}
		return pluginkit.Result{Result: map[string]any{}}, nil
	}
	if rerr := inst.root.Remove(rootName(norm)); rerr != nil {
		return pluginkit.Result{}, mapOSError(rerr)
	}
	return pluginkit.Result{Result: map[string]any{}}, nil
}
