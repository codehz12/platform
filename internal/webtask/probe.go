package webtask

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"
)

// handleProbe implements probe {url}. Probe reports ordinary remote outcomes
// (private address, auth-required, HTML, HTTP status, network errors) in the
// result instead of as RPC errors. It returns an RPC error only for malformed
// parameters, cancellation of the caller's context, or an internal failure.
func (s *Service) handleProbe(ctx context.Context, params map[string]any) (map[string]any, error) {
	values, perr := validateStringParams(params, "probe", []string{"url"}, "url")
	if perr != nil {
		return nil, perr
	}
	rawURL := values[0]
	result := map[string]any{
		"direct":      false,
		"reason":      "",
		"status":      0,
		"contentType": "",
		"filename":    "download",
		"size":        int64(0),
		"finalUrl":    "",
	}
	u, perr := parseTargetURL(rawURL)
	if perr != nil {
		result["reason"] = probeReason(perr.Code)
		return result, nil
	}
	result["filename"] = filenameFromURL(u)
	result["finalUrl"] = u.String()

	probeCtx, cancel := context.WithTimeout(ctx, s.probeTimeout)
	defer cancel()

	headers := make(http.Header)
	headers.Set("Range", "bytes=0-0")
	headers.Set("Accept-Encoding", "identity")
	req, rerr := s.request(probeCtx, http.MethodGet, u.String(), headers)
	if rerr != nil {
		result["reason"] = probeReason(rerr.Code)
		return result, nil
	}

	resp, err := s.client.Do(req)
	if err != nil {
		if resp != nil {
			fillProbeResponseFields(result, resp)
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
		}
		werr := mapNetworkError(probeCtx, err)
		if werr.Code == CodeCanceled && ctx.Err() == context.Canceled {
			return nil, werr
		}
		result["direct"] = false
		result["reason"] = probeReason(werr.Code)
		return result, nil
	}
	defer func() { _ = resp.Body.Close() }()

	fillProbeResponseFields(result, resp)
	direct, reason := s.classifyProbeResponse(resp)
	result["direct"] = direct
	result["reason"] = reason
	if reason == "too_large" {
		return result, nil
	}

	// The response headers decide the probe. Drain at most the first 64 KiB so
	// an inattentive server cannot make probe read an unbounded body; the data
	// is discarded and never inspected or returned. A body that stalls past the
	// 8s budget is a timeout even though headers arrived, matching the probe's
	// overall deadline.
	if s.probeReadLimit > 0 {
		_, readErr := io.CopyN(io.Discard, resp.Body, s.probeReadLimit)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			if probeCtx.Err() == context.DeadlineExceeded {
				result["direct"] = false
				result["reason"] = "timeout"
				return result, nil
			}
			if ctx.Err() == context.Canceled {
				return nil, NewError(CodeCanceled, "probe was canceled", false)
			}
		}
	}
	return result, nil
}

func fillProbeResponseFields(result map[string]any, resp *http.Response) {
	if resp == nil {
		return
	}
	result["status"] = resp.StatusCode
	result["contentType"] = resp.Header.Get("Content-Type")
	// A probe uses Range: bytes=0-0. Some servers answer 206 with
	// Content-Length: 1 and the real total in Content-Range. Never report the
	// one-byte range length as the file size.
	size := resp.ContentLength
	if resp.StatusCode == http.StatusPartialContent {
		if total, ok := contentRangeTotal(resp.Header.Get("Content-Range")); ok {
			size = total
		} else {
			size = 0
		}
	}
	if size > 0 {
		result["size"] = size
	}
	final := resp.Request
	if final != nil && final.URL != nil {
		result["finalUrl"] = final.URL.String()
		result["filename"] = filenameFromResponse(resp)
	}
}

func (s *Service) classifyProbeResponse(resp *http.Response) (bool, string) {
	if resp == nil {
		return false, "network"
	}
	status := resp.StatusCode
	if status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusProxyAuthRequired {
		return false, "auth_required"
	}
	if status < 200 || status >= 300 {
		return false, "http_status"
	}
	if responseExceedsLimit(resp, s.maxDownloadBytes) {
		return false, "too_large"
	}
	if isAttachment(resp.Header.Get("Content-Disposition")) {
		return true, "attachment"
	}
	contentType := resp.Header.Get("Content-Type")
	if !isHTMLContentType(contentType) {
		return true, "content_type"
	}
	return false, "html_page"
}

func responseExceedsLimit(resp *http.Response, limit int64) bool {
	if resp == nil || limit <= 0 {
		return false
	}
	if resp.ContentLength > limit {
		return true
	}
	if resp.StatusCode == http.StatusPartialContent {
		if total, ok := contentRangeTotal(resp.Header.Get("Content-Range")); ok && total > limit {
			return true
		}
	}
	return false
}

func contentRangeTotal(value string) (int64, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	slash := strings.LastIndex(value, "/")
	if slash < 0 || slash == len(value)-1 {
		return 0, false
	}
	total := strings.TrimSpace(value[slash+1:])
	if total == "*" {
		return 0, false
	}
	n, err := strconv.ParseInt(total, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func probeReason(code string) string {
	switch code {
	case CodeUnsupportedURL:
		return "unsupported_url"
	case CodePrivateAddress:
		return "private_address"
	case CodeNetwork:
		return "network"
	case CodeTimeout:
		return "timeout"
	case CodeTooLarge:
		return "too_large"
	case CodeAuthRequired:
		return "auth_required"
	case CodeHTMLPage, CodeNotDirect:
		return "html_page"
	case CodeNotFound:
		return "http_status"
	case CodeCanceled:
		return "canceled"
	default:
		return "network"
	}
}

func isHTMLContentType(value string) bool {
	if value == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(value, ";", 2)[0]))
	}
	switch strings.ToLower(mediaType) {
	case "text/html", "application/xhtml+xml", "application/xhtml", "text/xhtml":
		return true
	default:
		return false
	}
}

func isAttachment(value string) bool {
	if value == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		// Be conservative for a malformed attachment header: an explicit
		// "attachment" disposition still means the server intends a download.
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "attachment")
	}
	return strings.EqualFold(mediaType, "attachment")
}

func filenameFromResponse(resp *http.Response) string {
	if resp == nil {
		return "download"
	}
	if name := filenameFromContentDisposition(resp.Header.Get("Content-Disposition")); name != "" {
		return sanitizeFilename(name)
	}
	if resp.Request != nil && resp.Request.URL != nil {
		return filenameFromURL(resp.Request.URL)
	}
	return "download"
}

func filenameFromURL(u *url.URL) string {
	if u == nil {
		return "download"
	}
	return sanitizeFilename(path.Base(u.Path))
}

func filenameFromContentDisposition(value string) string {
	if value == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	// mime.ParseMediaType handles RFC 2231 filename* and gives it precedence
	// over the plain filename parameter. It stores the decoded result under
	// "filename".
	if name := strings.TrimSpace(params["filename"]); name != "" {
		return name
	}
	return ""
}

// sanitizeFilename reduces a proposed name to one safe path segment.
func sanitizeFilename(name string) string {
	if !utf8.ValidString(name) {
		return "download"
	}
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimSpace(name)
	var b strings.Builder
	changed := false
	for _, r := range name {
		if r == 0 || r < 0x20 || r == 0x7f {
			changed = true
			continue
		}
		b.WriteRune(r)
	}
	name = strings.TrimSpace(b.String())
	if changed && name == "" {
		return "download"
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "download"
	}
	if !utf8.ValidString(name) {
		return "download"
	}
	return name
}
