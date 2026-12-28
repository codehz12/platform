package instance

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"platform/pkg/protocol"
)

func meta(pluginID, sessionID, capability, instanceID string) InstanceMeta {
	return InstanceMeta{
		InstanceID: instanceID,
		SessionID:  sessionID,
		Capability: capability,
		PluginID:   pluginID,
	}
}

func requireErrorCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want *protocol.Error with code %q", want)
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		t.Fatalf("error type = %T (%v), want *protocol.Error", err, err)
	}
	if pe.Code != want {
		t.Fatalf("error code = %q, want %q (err: %v)", pe.Code, want, err)
	}
	if pe.Retryable {
		t.Errorf("error code %q retryable = true, want false", pe.Code)
	}
}

func TestRegisterAndLookup(t *testing.T) {
	m := NewManager()
	want := meta("pty", "s1", "pty.v1", "pty-1")
	if err := m.Register("pty", want); err != nil {
		t.Fatalf("Register() = %v", err)
	}
	got, err := m.Lookup("s1", "pty.v1", "pty-1")
	if err != nil {
		t.Fatalf("Lookup() = %v", err)
	}
	if got != want {
		t.Errorf("Lookup() = %+v, want %+v", got, want)
	}

	// 同一插件可登记多个实例，彼此独立。
	other := meta("pty", "s1", "pty.v1", "pty-2")
	if err := m.Register("pty", other); err != nil {
		t.Fatalf("Register(second) = %v", err)
	}
	got, err = m.Lookup("s1", "pty.v1", "pty-2")
	if err != nil || got != other {
		t.Fatalf("Lookup(second) = %+v, %v, want %+v", got, err, other)
	}
}

func TestRegisterValidation(t *testing.T) {
	m := NewManager()
	base := meta("pty", "s1", "pty.v1", "pty-1")

	cases := []struct {
		name     string
		pluginID string
		meta     InstanceMeta
		code     string
	}{
		{"empty pluginID", "", base, "protocol.bad_frame"},
		{"empty instanceID", "pty", meta("pty", "s1", "pty.v1", ""), "protocol.bad_frame"},
		{"empty sessionID", "pty", meta("pty", "", "pty.v1", "pty-1"), "protocol.bad_frame"},
		{"empty capability", "pty", meta("pty", "s1", "", "pty-1"), "protocol.bad_frame"},
		{"empty meta pluginID", "pty", meta("", "s1", "pty.v1", "pty-1"), "protocol.bad_frame"},
		{"plugin identity mismatch", "pty", meta("fs", "s1", "pty.v1", "pty-1"), "permission.denied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := m.Register(tc.pluginID, tc.meta)
			requireErrorCode(t, err, tc.code)
		})
	}

	// 被拒绝的注册都不应留下索引项。
	if _, err := m.Lookup("s1", "pty.v1", "pty-1"); err == nil {
		t.Fatal("rejected Register left an instance behind")
	}
}

func TestRegisterDuplicateSamePluginReturnsExists(t *testing.T) {
	m := NewManager()
	first := meta("pty", "s1", "pty.v1", "pty-1")
	if err := m.Register("pty", first); err != nil {
		t.Fatalf("Register(first) = %v", err)
	}
	err := m.Register("pty", meta("pty", "s2", "pty.v1", "pty-1"))
	requireErrorCode(t, err, "instance.exists")
	// 重复注册失败不能覆盖已有元数据。
	got, err := m.Lookup("s1", "pty.v1", "pty-1")
	if err != nil || got != first {
		t.Fatalf("Lookup() after duplicate = %+v, %v, want %+v", got, err, first)
	}

	// 不同插件允许使用相同 instanceID（唯一性只在插件内）。
	fsMeta := meta("fs", "s1", "fs.v1", "pty-1")
	if err := m.Register("fs", fsMeta); err != nil {
		t.Fatalf("Register(other plugin, same instanceID) = %v", err)
	}
	if got, err := m.Lookup("s1", "fs.v1", "pty-1"); err != nil || got != fsMeta {
		t.Fatalf("Lookup(fs) = %+v, %v, want %+v", got, err, fsMeta)
	}
	if got, err := m.Lookup("s1", "pty.v1", "pty-1"); err != nil || got != first {
		t.Fatalf("Lookup(pty) = %+v, %v, want %+v", got, err, first)
	}
}

func TestLookupValidatesSessionCapabilityAndPlugin(t *testing.T) {
	m := NewManager()
	ptyMeta := meta("pty", "s1", "pty.v1", "pty-1")
	fsMeta := meta("fs", "s1", "fs.v1", "fs-1")
	if err := m.Register("pty", ptyMeta); err != nil {
		t.Fatalf("Register(pty) = %v", err)
	}
	if err := m.Register("fs", fsMeta); err != nil {
		t.Fatalf("Register(fs) = %v", err)
	}

	cases := []struct {
		name       string
		sessionID  string
		capability string
		instanceID string
	}{
		{"unknown instance", "s1", "pty.v1", "nope"},
		{"wrong session", "s2", "pty.v1", "pty-1"},
		{"wrong capability", "s1", "pty.v2", "pty-1"},
		{"capability of another plugin", "s1", "fs.v1", "pty-1"},
		{"instance of another plugin", "s1", "pty.v1", "fs-1"},
		{"empty session", "", "pty.v1", "pty-1"},
		{"empty capability", "s1", "", "pty-1"},
		{"empty instance", "s1", "pty.v1", ""},
		{"all empty", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := m.Lookup(tc.sessionID, tc.capability, tc.instanceID); err == nil {
				t.Fatal("Lookup() = nil error, want instance.not_found")
			} else {
				requireErrorCode(t, err, "instance.not_found")
			}
		})
	}

	// 正向仍可查到，且不会跨插件误配。
	if got, err := m.Lookup("s1", "pty.v1", "pty-1"); err != nil || got != ptyMeta {
		t.Fatalf("Lookup(pty) = %+v, %v", got, err)
	}
	if got, err := m.Lookup("s1", "fs.v1", "fs-1"); err != nil || got != fsMeta {
		t.Fatalf("Lookup(fs) = %+v, %v", got, err)
	}
}

func TestLookupAmbiguousInstanceIDFailsClosed(t *testing.T) {
	m := NewManager()
	if err := m.Register("pty", meta("pty", "s1", "pty.v1", "same")); err != nil {
		t.Fatalf("Register(pty) = %v", err)
	}
	if err := m.Register("fs", meta("fs", "s1", "pty.v1", "same")); err != nil {
		t.Fatalf("Register(fs) = %v", err)
	}
	// 能力本应单提供者；若两个插件都登记了同能力、同实例 ID、同 Session，
	// Lookup 无法确定归属，必须按未找到处理而不是任选一个。
	_, err := m.Lookup("s1", "pty.v1", "same")
	requireErrorCode(t, err, "instance.not_found")

	// 两个登记都属于 pty.v1；以其它能力查询时不能误命中其中任何一个。
	_, err = m.Lookup("s1", "fs.v1", "same")
	requireErrorCode(t, err, "instance.not_found")
}

func TestUnregister(t *testing.T) {
	m := NewManager()
	ptyMeta := meta("pty", "s1", "pty.v1", "pty-1")
	fsMeta := meta("fs", "s1", "fs.v1", "fs-1")
	if err := m.Register("pty", ptyMeta); err != nil {
		t.Fatalf("Register(pty) = %v", err)
	}
	if err := m.Register("fs", fsMeta); err != nil {
		t.Fatalf("Register(fs) = %v", err)
	}

	// 不属于该插件的 instanceID 不能注销。
	err := m.Unregister("fs", "pty-1")
	requireErrorCode(t, err, "instance.not_found")
	if got, err := m.Lookup("s1", "pty.v1", "pty-1"); err != nil || got != ptyMeta {
		t.Fatalf("wrong-plugin Unregister changed pty instance: %+v, %v", got, err)
	}

	// 未知实例/插件同样是 instance.not_found。
	requireErrorCode(t, m.Unregister("pty", "missing"), "instance.not_found")
	requireErrorCode(t, m.Unregister("nope", "pty-1"), "instance.not_found")
	requireErrorCode(t, m.Unregister("", ""), "instance.not_found")

	if err := m.Unregister("pty", "pty-1"); err != nil {
		t.Fatalf("Unregister() = %v", err)
	}
	if _, err := m.Lookup("s1", "pty.v1", "pty-1"); err == nil {
		t.Fatal("Unregister left instance behind")
	}
	// 重复注销返回 instance.not_found。
	requireErrorCode(t, m.Unregister("pty", "pty-1"), "instance.not_found")

	// 其它插件实例不受影响。
	if got, err := m.Lookup("s1", "fs.v1", "fs-1"); err != nil || got != fsMeta {
		t.Fatalf("Unregister affected other plugin: %+v, %v", got, err)
	}
}

func TestDropPlugin(t *testing.T) {
	m := NewManager()
	ptyMetas := []InstanceMeta{
		meta("pty", "s1", "pty.v1", "pty-b"),
		meta("pty", "s1", "pty.v1", "pty-a"),
		meta("pty", "s1", "pty.v1", "pty-c"),
	}
	for _, im := range ptyMetas {
		if err := m.Register("pty", im); err != nil {
			t.Fatalf("Register(%s) = %v", im.InstanceID, err)
		}
	}
	fsMeta := meta("fs", "s1", "fs.v1", "fs-1")
	if err := m.Register("fs", fsMeta); err != nil {
		t.Fatalf("Register(fs) = %v", err)
	}

	got := m.DropPlugin("pty")
	if len(got) != len(ptyMetas) {
		t.Fatalf("DropPlugin(pty) returned %d metas, want %d", len(got), len(ptyMetas))
	}
	// 返回按 InstanceID 稳定排序。
	for i, wantID := range []string{"pty-a", "pty-b", "pty-c"} {
		if got[i].InstanceID != wantID {
			t.Errorf("DropPlugin(pty)[%d].InstanceID = %q, want %q", i, got[i].InstanceID, wantID)
		}
	}
	for _, im := range ptyMetas {
		if _, err := m.Lookup("s1", "pty.v1", im.InstanceID); err == nil {
			t.Errorf("instance %q remains registered after DropPlugin", im.InstanceID)
		} else {
			requireErrorCode(t, err, "instance.not_found")
		}
	}
	if again := m.DropPlugin("pty"); len(again) != 0 {
		t.Errorf("second DropPlugin(pty) = %+v, want empty", again)
	}
	if unknown := m.DropPlugin("nope"); len(unknown) != 0 {
		t.Errorf("DropPlugin(nope) = %+v, want empty", unknown)
	}

	// 其它插件不受影响。
	if got, err := m.Lookup("s1", "fs.v1", "fs-1"); err != nil || got != fsMeta {
		t.Fatalf("DropPlugin(pty) affected fs: %+v, %v", got, err)
	}
	if got := m.DropPlugin("fs"); len(got) != 1 || got[0] != fsMeta {
		t.Fatalf("DropPlugin(fs) = %+v, want [%+v]", got, fsMeta)
	}
	if got := m.DropPlugin("fs"); len(got) != 0 {
		t.Fatalf("DropPlugin(fs) after clear = %+v, want empty", got)
	}
}

func TestManagerZeroValueAndNilSafe(t *testing.T) {
	// 未调用 NewManager 的零值 Manager 也应可用。
	var m Manager
	want := meta("pty", "s1", "pty.v1", "pty-1")
	if err := m.Register("pty", want); err != nil {
		t.Fatalf("zero-value Register() = %v", err)
	}
	if got, err := m.Lookup("s1", "pty.v1", "pty-1"); err != nil || got != want {
		t.Fatalf("zero-value Lookup() = %+v, %v", got, err)
	}
	if err := m.Unregister("pty", "pty-1"); err != nil {
		t.Fatalf("zero-value Unregister() = %v", err)
	}
	if got := m.DropPlugin("pty"); len(got) != 0 {
		t.Fatalf("zero-value DropPlugin() = %+v, want empty", got)
	}
}

func TestManagerConcurrentRegisterLookupUnregister(t *testing.T) {
	m := NewManager()
	const goroutines = 8
	const iterations = 100

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*iterations)
	for g := 0; g < goroutines; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			pluginID := fmt.Sprintf("plugin-%d", g%2)
			capability := fmt.Sprintf("cap-%d", g%2)
			for i := 0; i < iterations; i++ {
				im := meta(pluginID, "s1", capability, fmt.Sprintf("inst-%d-%d", g, i))
				if err := m.Register(pluginID, im); err != nil {
					errCh <- fmt.Errorf("Register(%s): %w", im.InstanceID, err)
					continue
				}
				got, err := m.Lookup("s1", capability, im.InstanceID)
				if err != nil {
					errCh <- fmt.Errorf("Lookup(%s): %w", im.InstanceID, err)
					continue
				}
				if got != im {
					errCh <- fmt.Errorf("Lookup(%s) = %+v, want %+v", im.InstanceID, got, im)
					continue
				}
				if _, err := m.Lookup("other-session", capability, im.InstanceID); err == nil {
					errCh <- fmt.Errorf("Lookup(%s) with wrong session succeeded", im.InstanceID)
					continue
				}
				if err := m.Unregister(pluginID, im.InstanceID); err != nil {
					errCh <- fmt.Errorf("Unregister(%s): %w", im.InstanceID, err)
					continue
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	for _, pluginID := range []string{"plugin-0", "plugin-1"} {
		if got := m.DropPlugin(pluginID); len(got) != 0 {
			t.Errorf("DropPlugin(%s) after concurrent cleanup = %+v, want empty", pluginID, got)
		}
	}
}

func TestManagerConcurrentDuplicateRegisterExactlyOneWins(t *testing.T) {
	m := NewManager()
	const goroutines = 16
	im := meta("pty", "s1", "pty.v1", "same-id")

	start := make(chan struct{})
	var wg sync.WaitGroup
	var successes atomic.Int32
	var exists atomic.Int32
	unexpected := make(chan error, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := m.Register("pty", im)
			switch {
			case err == nil:
				successes.Add(1)
			default:
				var pe *protocol.Error
				if errors.As(err, &pe) && pe.Code == "instance.exists" {
					exists.Add(1)
				} else {
					unexpected <- err
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(unexpected)
	for err := range unexpected {
		t.Errorf("unexpected Register error: %v", err)
	}
	if got := successes.Load(); got != 1 {
		t.Errorf("successful Register count = %d, want 1", got)
	}
	if got := exists.Load(); got != goroutines-1 {
		t.Errorf("instance.exists count = %d, want %d", got, goroutines-1)
	}
	if got, err := m.Lookup("s1", "pty.v1", "same-id"); err != nil || got != im {
		t.Fatalf("Lookup() = %+v, %v, want registered instance", got, err)
	}
	if dropped := m.DropPlugin("pty"); len(dropped) != 1 {
		t.Errorf("DropPlugin() = %+v, want 1 entry", dropped)
	}
}

func TestManagerConcurrentDropAndLookup(t *testing.T) {
	m := NewManager()
	for i := 0; i < 50; i++ {
		im := meta("pty", "s1", "pty.v1", fmt.Sprintf("inst-%d", i))
		if err := m.Register("pty", im); err != nil {
			t.Fatalf("Register(%s) = %v", im.InstanceID, err)
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = m.Lookup("s1", "pty.v1", fmt.Sprintf("inst-%d", i))
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = m.DropPlugin("pty")
		}()
	}
	wg.Wait()
	if dropped := m.DropPlugin("pty"); len(dropped) != 0 {
		t.Errorf("DropPlugin() after concurrent drop = %+v, want empty", dropped)
	}
}
