package traffic

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

func TestCountingListenerCountsBothDirectionsAndConnections(t *testing.T) {
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	ln := reg.WrapListener("api", base)
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()

	client, err := net.Dial("tcp", base.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	serverConn := <-accepted
	defer serverConn.Close()

	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := serverConn.Read(buf); err != nil {
		t.Fatal(err)
	}
	if _, err := serverConn.Write([]byte("world!")); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Read(make([]byte, 6)); err != nil {
		t.Fatal(err)
	}

	s := reg.Snapshot()["api"]
	if s.RXBytes != 5 || s.TXBytes != 6 {
		t.Fatalf("rx/tx = %d/%d, want 5/6", s.RXBytes, s.TXBytes)
	}
	if s.TotalConnections != 1 || s.ActiveConnections != 1 {
		t.Fatalf("connections = total %d active %d, want 1/1", s.TotalConnections, s.ActiveConnections)
	}
	_ = serverConn.Close()
	deadline := time.Now().Add(time.Second)
	for reg.Snapshot()["api"].ActiveConnections != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := reg.Snapshot()["api"].ActiveConnections; got != 0 {
		t.Fatalf("active after close = %d", got)
	}
}

func TestRegistryRunLogsDeltasAndFinalSummary(t *testing.T) {
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	ln := reg.WrapListener("api", base)
	defer ln.Close()
	// Dial and write one request so the first interval logs a delta.
	client, err := net.Dial("tcp", base.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = conn.Read(make([]byte, 4)) }()
	_, _ = client.Write([]byte("ping"))
	time.Sleep(20 * time.Millisecond)

	var out strings.Builder
	logger := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		reg.Run(ctx, logger, 20*time.Millisecond)
		close(done)
	}()
	time.Sleep(60 * time.Millisecond)
	cancel()
	<-done
	_ = client.Close()
	_ = conn.Close()
	text := out.String()
	if !strings.Contains(text, "traffic summary") || !strings.Contains(text, "api_rx_bytes=4") {
		t.Fatalf("summary missing expected delta: %s", text)
	}
	if !strings.Contains(text, "traffic final summary") {
		t.Fatalf("final summary missing: %s", text)
	}
}
