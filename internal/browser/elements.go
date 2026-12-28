package browser

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxElements is the maximum number of interactive elements returned in one
// snapshot.
const MaxElements = 80

// maxElementNameRunes bounds each element name so the JSON result stays well
// below the 64 KiB plugin header limit.
const maxElementNameRunes = 80

// Element is one visible, interactive page element in snapshot metadata.
// Coordinates are CSS pixels in the view's current viewport, matching the
// screenshot.
type Element struct {
	ID     int     `json:"id"`
	Tag    string  `json:"tag"`
	Role   string  `json:"role"`
	Name   string  `json:"name"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// SnapshotMeta is the JSON payload returned by the page extraction script.
type SnapshotMeta struct {
	URL               string    `json:"url"`
	Title             string    `json:"title"`
	Width             int       `json:"width"`
	Height            int       `json:"height"`
	Elements          []Element `json:"elements"`
	ElementsTruncated bool      `json:"elementsTruncated"`
}

// elementExtractionScript walks visible interactive elements in DOM order.
// It deliberately never reads input.value, textarea.value, or the text of a
// contenteditable region: those may contain user-entered data. It returns a
// JSON string via JSON.stringify so Runtime.evaluate can transfer it safely.
const elementExtractionScript = `(() => {
  const MAX = 80;
  const vw = window.innerWidth || 412;
  const vh = window.innerHeight || 732;
  const selector = [
    'a[href]',
    'button',
    'input:not([type="hidden"])',
    'textarea',
    'select',
    '[contenteditable=""]',
    '[contenteditable="true"]',
    '[contenteditable="plaintext-only"]',
    '[role="button"]',
    '[role="link"]'
  ].join(',');
  const nodes = document.querySelectorAll(selector);
  const out = [];
  let truncated = false;
  for (let i = 0; i < nodes.length; i++) {
    const el = nodes[i];
    if (el.disabled) continue;
    if (el.closest('[aria-hidden="true"]')) continue;
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) continue;
    const style = window.getComputedStyle(el);
    if (style.display === 'none' || style.visibility === 'hidden' || style.visibility === 'collapse' || style.opacity === '0' || style.pointerEvents === 'none') continue;
    const left = Math.max(0, rect.left);
    const top = Math.max(0, rect.top);
    const right = Math.min(vw, rect.right);
    const bottom = Math.min(vh, rect.bottom);
    if (right - left < 1 || bottom - top < 1) continue;
    if (out.length >= MAX) { truncated = true; break; }
    const tag = el.tagName.toLowerCase().slice(0, 32);
    let role = (el.getAttribute('role') || '').trim().slice(0, 32);
    if (!role) {
      if (tag === 'a') role = 'link';
      else if (tag === 'button') role = 'button';
      else if (tag === 'textarea') role = 'textbox';
      else if (tag === 'select') role = 'combobox';
      else if (tag === 'input') {
        const t = (el.getAttribute('type') || 'text').toLowerCase();
        if (t === 'checkbox' || t === 'radio') role = t;
        else if (t === 'submit' || t === 'button' || t === 'reset') role = 'button';
        else role = 'textbox';
      } else if (el.isContentEditable) role = 'textbox';
    }
    const attr = (n) => { const v = el.getAttribute(n); return v ? v.trim() : ''; };
    let name = attr('aria-label');
    if (!name) name = attr('placeholder');
    const editable = tag === 'input' || tag === 'textarea' || el.isContentEditable;
    if (!name && !editable) {
      const text = el.innerText || el.textContent || '';
      name = text.replace(/\s+/g, ' ').trim();
    }
    if (!name) name = attr('name');
    if (!name) name = attr('id');
    if (name.length > 80) name = name.slice(0, 80);
    out.push({
      id: out.length + 1,
      tag: tag,
      role: role,
      name: name,
      x: Math.round(left),
      y: Math.round(top),
      width: Math.round(right - left),
      height: Math.round(bottom - top)
    });
  }
  return JSON.stringify({
    url: String(window.location.href).slice(0, 2048),
    title: String(document.title || '').slice(0, 1024),
    width: vw,
    height: vh,
    elements: out,
    elementsTruncated: truncated
  });
})()`

// parseSnapshotMeta decodes the extraction script result and normalizes it
// against the default viewport. See parseSnapshotMetaForViewport for sessions
// with a resized viewport.
func parseSnapshotMeta(raw string) (*SnapshotMeta, error) {
	return parseSnapshotMetaForViewport(raw, ViewportWidth, ViewportHeight)
}

// parseSnapshotMetaForViewport decodes the extraction script result and
// normalizes element geometry against the view's current viewport.
func parseSnapshotMetaForViewport(raw string, width, height int) (*SnapshotMeta, error) {
	var meta SnapshotMeta
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		return nil, fmt.Errorf("browser: parse snapshot metadata: %w", err)
	}
	normalizeMetaForViewport(&meta, width, height)
	return &meta, nil
}

func normalizeMeta(meta *SnapshotMeta) {
	normalizeMetaForViewport(meta, ViewportWidth, ViewportHeight)
}

func normalizeMetaForViewport(meta *SnapshotMeta, width, height int) {
	if meta == nil {
		return
	}
	if width <= 0 {
		width = ViewportWidth
	}
	if height <= 0 {
		height = ViewportHeight
	}
	meta.URL = truncateRunes(meta.URL, 2048)
	meta.Title = truncateRunes(meta.Title, 1024)
	if len(meta.Elements) > MaxElements {
		meta.Elements = meta.Elements[:MaxElements]
		meta.ElementsTruncated = true
	}
	for i := range meta.Elements {
		e := &meta.Elements[i]
		e.ID = i + 1
		e.Tag = truncateRunes(strings.ToLower(strings.TrimSpace(e.Tag)), 32)
		e.Role = truncateRunes(strings.TrimSpace(e.Role), 32)
		e.Name = truncateRunes(strings.TrimSpace(e.Name), maxElementNameRunes)
		// Keep coordinates inside the viewport even if a page or test supplied
		// values outside it.
		e.X = clamp(e.X, 0, float64(width))
		e.Y = clamp(e.Y, 0, float64(height))
		e.Width = clamp(e.Width, 0, float64(width)-e.X)
		e.Height = clamp(e.Height, 0, float64(height)-e.Y)
	}
}

func clamp(v, min, max float64) float64 {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max])
}
