package pluginhost

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestManagedBuiltinEnableDisable(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	spec := helperSpec("dsh", "webapp.runtime.v1", "normal", "--marker="+marker)
	spec.Managed = true
	spec.RestartPolicy = "never"
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"), spec)
	host := newFakeHostAPI()
	m := newTestManager(t, cfg, host)

	// Persisted disabled state applies before Start and must not launch the
	// managed plugin.
	if err := m.SetBuiltinEnabled(context.Background(), "dsh", false); err != nil {
		t.Fatalf("pre-start disable: %v", err)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	st := statusOf(t, m, "dsh")
	if !st.Disabled || st.Healthy || st.Failed {
		t.Fatalf("pre-disabled status = %+v", st)
	}
	if records := readMarker(t, marker); len(records) != 0 {
		t.Fatalf("disabled managed plugin launched: %+v", records)
	}

	if err := m.SetBuiltinEnabled(context.Background(), "dsh", true); err != nil {
		t.Fatalf("enable: %v", err)
	}
	waitFor(t, 3*time.Second, "managed plugin healthy", func() bool { return statusOf(t, m, "dsh").Healthy })
	records := readMarker(t, marker)
	if len(records) != 1 {
		t.Fatalf("records after enable = %+v", records)
	}
	pid := records[0].PID

	if err := m.SetBuiltinEnabled(context.Background(), "dsh", false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	st = statusOf(t, m, "dsh")
	if !st.Disabled || st.Healthy {
		t.Fatalf("disabled status = %+v", st)
	}
	waitProcessGone(t, pid, 2*time.Second)

	if err := m.SetBuiltinEnabled(context.Background(), "dsh", true); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	waitFor(t, 3*time.Second, "managed plugin healthy after re-enable", func() bool { return statusOf(t, m, "dsh").Healthy })
	if records := readMarker(t, marker); len(records) != 2 {
		t.Fatalf("records after re-enable = %+v", records)
	}
}

func TestManagedBuiltinRestartPolicyNever(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker.jsonl")
	spec := helperSpec("dsh", "webapp.runtime.v1", "normal", "--marker="+marker)
	spec.Managed = true
	spec.RestartPolicy = "never"
	cfg := testConfig(filepath.Join(root, "run"), filepath.Join(root, "state"), spec)
	m := newTestManager(t, cfg, newFakeHostAPI())
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, 3*time.Second, "managed plugin healthy", func() bool { return statusOf(t, m, "dsh").Healthy })
	records := readMarker(t, marker)
	if len(records) != 1 {
		t.Fatalf("records = %+v", records)
	}
	// Kill the plugin; RestartPolicy=never must leave it failed and launch no
	// replacement process.
	if err := syscall.Kill(records[0].PID, syscall.SIGKILL); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	waitFor(t, 3*time.Second, "managed plugin failed", func() bool {
		st := statusOf(t, m, "dsh")
		return st.Failed && !st.Healthy
	})
	time.Sleep(300 * time.Millisecond)
	if got := readMarker(t, marker); len(got) != 1 {
		t.Fatalf("RestartPolicy=never relaunched plugin: %+v", got)
	}
}
