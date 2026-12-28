package hostterm

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestTmuxAdapterListAndAttachSpec(t *testing.T) {
	a := &tmuxAdapter{bin: "/fake/tmux", run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "/fake/tmux" {
			t.Fatalf("bin = %q", name)
		}
		if !reflect.DeepEqual(args, []string{"list-sessions", "-F", tmuxListFormat}) {
			t.Fatalf("tmux args = %#v", args)
		}
		return []byte("$0\twork\t120\t36\t1766000000\t2\r\n$1\tother\t0\t0\t1766000001\t0\n"), nil
	}}
	got, err := a.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("sessions = %#v", got)
	}
	if got[0].Source != "tmux" || got[0].Key != "$0" || got[0].Name != "work" ||
		got[0].Cols != 120 || got[0].Rows != 36 || got[0].CreatedAtMs != 1766000000000 ||
		got[0].AttachedClients != 2 || !got[0].Attached || !got[0].HasCreated {
		t.Fatalf("first session = %#v", got[0])
	}
	if got[1].Cols != defaultCols || got[1].Rows != defaultRows || got[1].Attached || got[1].AttachedClients != 0 {
		t.Fatalf("second session defaults = %#v", got[1])
	}
	spec, err := a.AttachSpec(got[0])
	if err != nil {
		t.Fatal(err)
	}
	if spec.path != "/fake/tmux" || !reflect.DeepEqual(spec.args, []string{"attach-session", "-t", "$0"}) {
		t.Fatalf("attach spec = %#v", spec)
	}
	if _, err := a.AttachSpec(hostSession{Key: "-danger"}); err == nil {
		t.Fatal("invalid session key accepted")
	}
}

func TestTmuxNoServerIsEmptyNotUnavailable(t *testing.T) {
	a := &tmuxAdapter{bin: "/fake/tmux", run: func(context.Context, string, ...string) ([]byte, error) {
		return []byte("no server running on /tmp/tmux-1000/default\n"), errors.New("exit status 1")
	}}
	got, err := a.List(context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("no-server list = %#v, %v", got, err)
	}
	a.run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("permission denied\n"), errors.New("exit status 1")
	}
	if _, err := a.List(context.Background()); err == nil {
		t.Fatal("real tmux error should be unavailable")
	}
}

func TestScreenAdapterListAndAttachSpec(t *testing.T) {
	a := &screenAdapter{bin: "/fake/screen", run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "/fake/screen" || !reflect.DeepEqual(args, []string{"-ls"}) {
			t.Fatalf("screen command = %q %#v", name, args)
		}
		return []byte("There are screens on:\n    12345.pts-0.host (Detached)\n    23456.work (Attached)\n    99999.dead (Dead ???)\n2 Sockets in /run/screen/S-user.\n"), nil
	}}
	got, err := a.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("sessions = %#v", got)
	}
	if got[0].Source != "screen" || got[0].Key != "12345.pts-0.host" || got[0].Name != "pts-0.host" ||
		got[0].Cols != defaultCols || got[0].Rows != defaultRows || got[0].Attached {
		t.Fatalf("detached session = %#v", got[0])
	}
	if got[1].Key != "23456.work" || !got[1].Attached || got[1].AttachedClients != 1 {
		t.Fatalf("attached session = %#v", got[1])
	}
	detachedSpec, err := a.AttachSpec(got[0])
	if err != nil || !reflect.DeepEqual(detachedSpec.args, []string{"-r", "12345.pts-0.host"}) {
		t.Fatalf("detached attach spec = %#v, %v", detachedSpec, err)
	}
	attachedSpec, err := a.AttachSpec(got[1])
	if err != nil || !reflect.DeepEqual(attachedSpec.args, []string{"-x", "23456.work"}) {
		t.Fatalf("attached attach spec = %#v, %v", attachedSpec, err)
	}
	if _, err := a.AttachSpec(hostSession{Key: "--help"}); err == nil {
		t.Fatal("invalid screen key accepted")
	}
}

func TestScreenNoSocketsIsEmpty(t *testing.T) {
	a := &screenAdapter{bin: "/fake/screen", run: func(context.Context, string, ...string) ([]byte, error) {
		return []byte("No Sockets found in /run/screen/S-user.\n"), errors.New("exit status 1")
	}}
	got, err := a.List(context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("no sockets list = %#v, %v", got, err)
	}
}

func TestResolveAdaptersHonorsOrderAndMissingTools(t *testing.T) {
	lookup := func(name string) (string, error) {
		switch name {
		case "screen":
			return "/bin/screen", nil
		default:
			return "", errors.New("missing")
		}
	}
	got := resolveAdapters([]string{"tmux", "screen", "screen"}, lookup)
	if len(got) != 1 || got[0].Source() != "screen" {
		t.Fatalf("adapters = %#v", got)
	}
	if got := resolveAdapters([]string{"tmux"}, lookup); len(got) != 0 {
		t.Fatalf("expected no tmux adapter, got %#v", got)
	}
}
