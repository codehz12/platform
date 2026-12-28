package browser

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type testCDPRequest struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func newCDPTestClient(t *testing.T, handle func(ctx context.Context, conn *websocket.Conn, req testCDPRequest) bool) (*cdpClient, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req testCDPRequest
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			if !handle(r.Context(), conn, req) {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	wsURL := "ws://" + strings.TrimPrefix(server.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := dialCDP(ctx, wsURL)
	if err != nil {
		t.Fatalf("dialCDP: %v", err)
	}
	t.Cleanup(client.close)
	return client, server
}

func writeTestCDP(t *testing.T, ctx context.Context, conn *websocket.Conn, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Errorf("marshal CDP message: %v", err)
		return
	}
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Errorf("write CDP message: %v", err)
	}
}

func TestCDPRequestResponseAndEventMatching(t *testing.T) {
	client, _ := newCDPTestClient(t, func(ctx context.Context, conn *websocket.Conn, req testCDPRequest) bool {
		switch req.Method {
		case "Test.echo":
			writeTestCDP(t, ctx, conn, map[string]any{
				"id":     req.ID,
				"result": map[string]any{"echo": "ok"},
			})
		case "Test.trigger":
			writeTestCDP(t, ctx, conn, map[string]any{
				"method": "Test.event",
				"params": map[string]any{"value": "hello"},
			})
			writeTestCDP(t, ctx, conn, map[string]any{"id": req.ID, "result": map[string]any{}})
		case "Test.boom":
			writeTestCDP(t, ctx, conn, map[string]any{
				"id":    req.ID,
				"error": map[string]any{"code": -32000, "message": "boom"},
			})
		case "Test.hang":
			// Deliberately never answer.
		}
		return true
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := client.call(ctx, "Test.echo", map[string]any{"value": 1})
	if err != nil {
		t.Fatalf("call echo: %v", err)
	}
	var echo struct {
		Echo string `json:"echo"`
	}
	if err := json.Unmarshal(res, &echo); err != nil || echo.Echo != "ok" {
		t.Fatalf("echo result = %s, err=%v", res, err)
	}

	sub := client.subscribe("Test.event", "Other.event")
	defer client.unsubscribe(sub)
	if _, err := client.call(ctx, "Test.trigger", nil); err != nil {
		t.Fatalf("call trigger: %v", err)
	}
	select {
	case ev := <-sub.ch:
		if ev.Method != "Test.event" {
			t.Fatalf("event method = %q", ev.Method)
		}
		var params struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal(ev.Params, &params); err != nil || params.Value != "hello" {
			t.Fatalf("event params = %s, err=%v", ev.Params, err)
		}
	case <-time.After(time.Second):
		t.Fatal("did not receive Test.event")
	}

	_, err = client.call(ctx, "Test.boom", nil)
	var ce *cdpError
	if !errors.As(err, &ce) || ce.Code != -32000 || ce.Message != "boom" {
		t.Fatalf("boom error = %v, want cdpError -32000 boom", err)
	}

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	if _, err := client.call(shortCtx, "Test.hang", nil); !errors.Is(err, errCDPTimeout) {
		t.Fatalf("hang error = %v, want errCDPTimeout", err)
	}
}

func TestCDPReadsLargeScreenshotSizedResponse(t *testing.T) {
	// A 60 KiB JPEG is ~80 KiB after base64; this exceeds the websocket
	// library's 32 KiB default read limit and used to kill the CDP reader on
	// ordinary pages.
	big := strings.Repeat("A", 100_000)
	client, _ := newCDPTestClient(t, func(ctx context.Context, conn *websocket.Conn, req testCDPRequest) bool {
		if req.Method == "Page.captureScreenshot" {
			writeTestCDP(t, ctx, conn, map[string]any{
				"id":     req.ID,
				"result": map[string]any{"data": big},
			})
		}
		return true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := client.call(ctx, "Page.captureScreenshot", map[string]any{})
	if err != nil {
		t.Fatalf("large response failed: %v", err)
	}
	var shot struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &shot); err != nil || shot.Data != big {
		t.Fatalf("large response truncated: len=%d err=%v", len(shot.Data), err)
	}
}

func TestCDPCallAfterCloseReturnsClosed(t *testing.T) {
	client, _ := newCDPTestClient(t, func(ctx context.Context, conn *websocket.Conn, req testCDPRequest) bool {
		return true
	})
	client.close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := client.call(ctx, "Test.echo", nil); !errors.Is(err, errCDPClosed) {
		t.Fatalf("call after close error = %v, want errCDPClosed", err)
	}
}

func TestCDPSubscriptionIgnoresUnsubscribedMethods(t *testing.T) {
	client, _ := newCDPTestClient(t, func(ctx context.Context, conn *websocket.Conn, req testCDPRequest) bool {
		if req.Method == "Test.trigger" {
			writeTestCDP(t, ctx, conn, map[string]any{"method": "Ignored.event", "params": map[string]any{}})
			writeTestCDP(t, ctx, conn, map[string]any{"method": "Wanted.event", "params": map[string]any{}})
			writeTestCDP(t, ctx, conn, map[string]any{"id": req.ID, "result": map[string]any{}})
		}
		return true
	})
	sub := client.subscribe("Wanted.event")
	defer client.unsubscribe(sub)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := client.call(ctx, "Test.trigger", nil); err != nil {
		t.Fatalf("call trigger: %v", err)
	}
	select {
	case ev := <-sub.ch:
		if ev.Method != "Wanted.event" {
			t.Fatalf("event method = %q, want Wanted.event", ev.Method)
		}
	case <-time.After(time.Second):
		t.Fatal("did not receive Wanted.event")
	}
	select {
	case ev := <-sub.ch:
		t.Fatalf("received unexpected event %q", ev.Method)
	default:
	}
}
