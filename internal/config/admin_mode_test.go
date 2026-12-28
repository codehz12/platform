package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdminModeLoadDefaultAndValidate(t *testing.T) {
	dir := t.TempDir()
	base := func(extra string) string {
		path := filepath.Join(dir, "config-"+strings.ReplaceAll(extra, "\n", "_")+".toml")
		raw := `pwa.origin = "https://node.example"
[listen]
addr = "127.0.0.1"
port = 8787
[state]
dir = "` + filepath.Join(dir, "state") + `"
[runtime]
dir = "` + filepath.Join(dir, "runtime") + `"
` + extra
		if err := writeConfigFile(path, raw); err != nil {
			t.Fatal(err)
		}
		return path
	}
	none, err := Load(base(""), func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if none.AdminMode != "managed" {
		t.Fatalf("default admin mode = %q, want managed", none.AdminMode)
	}
	owner, err := Load(base("[admin]\nmode = \"owner\"\nremote = false\n"), func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load owner: %v", err)
	}
	if owner.AdminMode != "owner" || owner.AdminRemote {
		t.Fatalf("owner config = mode %q remote %v", owner.AdminMode, owner.AdminRemote)
	}
	if err := owner.Validate(); err != nil {
		t.Fatalf("owner validate: %v", err)
	}
	bad, err := Load(base("[admin]\nmode = \"root\"\n"), func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load bad: %v", err)
	}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "admin.mode") {
		t.Fatalf("bad mode validate error = %v", err)
	}
}

func writeConfigFile(path, raw string) error {
	return os.WriteFile(path, []byte(raw), 0o600)
}
