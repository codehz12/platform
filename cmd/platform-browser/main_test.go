package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"

	"platform/internal/browser"
	"platform/pkg/pluginkit"
)

func TestRequiredNumberParamAcceptsJSONNumbers(t *testing.T) {
	for _, value := range []any{json.Number("390"), float64(390), float32(390), 390, int64(390)} {
		got, err := requiredNumberParam(map[string]any{"width": value}, "width")
		if err != nil {
			t.Errorf("requiredNumberParam(%T) error = %v", value, err)
			continue
		}
		if got != 390 {
			t.Errorf("requiredNumberParam(%T) = %v, want 390", value, got)
		}
	}
	for _, value := range []any{"390", true, math.NaN(), math.Inf(1)} {
		if _, err := requiredNumberParam(map[string]any{"width": value}, "width"); err == nil {
			t.Errorf("requiredNumberParam accepted %v (%T)", value, value)
		}
	}
}

func TestHandleRequestResizeValidation(t *testing.T) {
	m, err := browser.NewManager(browser.Options{Command: "chrome", ProfileDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	p := &browserPlugin{manager: m}

	cases := []struct {
		name   string
		params map[string]any
	}{
		{"missing width", map[string]any{"height": 500}},
		{"missing height", map[string]any{"width": 390}},
		{"string width", map[string]any{"width": "390", "height": 500}},
		{"fractional width", map[string]any{"width": 390.5, "height": 500}},
		{"fractional height", map[string]any{"width": 390, "height": 500.5}},
		{"too narrow", map[string]any{"width": 239, "height": 500}},
		{"too wide", map[string]any{"width": 1025, "height": 500}},
		{"too short", map[string]any{"width": 390, "height": 239}},
		{"too tall", map[string]any{"width": 390, "height": 1601}},
	}
	for _, tc := range cases {
		_, err := p.HandleRequest(context.Background(), pluginkit.Request{
			Op:     "resize",
			ViewID: "view-1",
			Params: tc.params,
		})
		var pe *pluginkit.Error
		if !errors.As(err, &pe) || pe.Code != browser.CodeInvalidRequest {
			t.Errorf("%s: error = %v, want %s", tc.name, err, browser.CodeInvalidRequest)
		}
	}
}
