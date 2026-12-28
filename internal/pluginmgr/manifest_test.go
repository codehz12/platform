package pluginmgr

import (
	"encoding/json"
	"strings"
	"testing"
)

func manifestMapForTest(t *testing.T) map[string]any {
	t.Helper()
	spec := newPackageSpec("dev.example.foo", "1.2.3", "foo.v1")
	raw := spec.manifestBytes(t)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func cloneMap(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func parseManifestMap(t *testing.T, m map[string]any) (*Manifest, []string, error) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return ParseManifest(raw)
}

func TestParseManifestValidAndWarnings(t *testing.T) {
	m := manifestMapForTest(t)
	m["unknownField"] = "ignored"
	m["anotherUnknown"] = 42
	raw, _ := json.Marshal(m)
	parsed, warnings, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	if parsed.ID != "dev.example.foo" || parsed.Version != "1.2.3" || parsed.ServerAPI != ">=1 <2" {
		t.Fatalf("parsed = %+v", parsed)
	}
	if len(parsed.Capabilities) != 1 || parsed.Capabilities[0] != "foo.v1" || len(parsed.HostAPI) != 1 || parsed.HostAPI[0] != "session.get" {
		t.Fatalf("caps=%v hostApi=%v", parsed.Capabilities, parsed.HostAPI)
	}
	if parsed.Runtime.Type != "process" || parsed.Runtime.Command != "bin/plugin" || parsed.Runtime.WorkDir != "" {
		t.Fatalf("runtime = %+v", parsed.Runtime)
	}
	if len(parsed.Runtime.Env) != 1 || parsed.Runtime.Env["PLUGIN_TEST"] != "1" || len(parsed.Runtime.Args) != 1 {
		t.Fatalf("runtime args/env = %+v", parsed.Runtime)
	}
	if len(warnings) != 2 || !strings.Contains(warnings[0], "anotherUnknown") || !strings.Contains(warnings[1], "unknownField") {
		t.Fatalf("warnings = %v", warnings)
	}
	if len(parsed.Warnings) != 2 {
		t.Fatalf("manifest warnings = %v", parsed.Warnings)
	}
}

func TestParseManifestClientExtensionAndPermissions(t *testing.T) {
	m := manifestMapForTest(t)
	m["permissions"] = map[string]any{
		"filesystem":        []string{"workspace"},
		"network":           map[string]any{"mode": "none"},
		"screenCapture":     false,
		"persistentStorage": map[string]any{"bytes": 1},
	}
	m["clientExtension"] = map[string]any{
		"version":     "0.1.0",
		"mode":        "declarative",
		"entry":       "client/index.html",
		"clientApi":   ">=1 <2",
		"hostApi":     []string{"client.clipboard"},
		"permissions": map[string]any{"storage": true},
	}
	if m["runtime"].(map[string]any)["workDir"] == nil {
		m["runtime"].(map[string]any)["workDir"] = "bin"
	}
	parsed, _, err := parseManifestMap(t, m)
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	if _, ok := parsed.Permissions["filesystem"]; !ok || len(parsed.Permissions) != 4 {
		t.Fatalf("permissions = %+v", parsed.Permissions)
	}
	if parsed.ClientExtension == nil || parsed.ClientExtension.Mode != "declarative" ||
		parsed.ClientExtension.Entry != "client/index.html" || parsed.ClientExtension.ClientAPI != ">=1 <2" ||
		len(parsed.ClientExtension.HostAPI) != 1 {
		t.Fatalf("clientExtension = %+v", parsed.ClientExtension)
	}
	// web is also supported in P1.
	m2 := manifestMapForTest(t)
	m2["clientExtension"] = map[string]any{"mode": "web", "entry": "client/index.html"}
	if _, _, err := parseManifestMap(t, m2); err != nil {
		t.Fatalf("web extension rejected: %v", err)
	}
	// Empty capabilities are syntactically valid; enable-time validation rejects.
	m3 := manifestMapForTest(t)
	m3["capabilities"] = []string{}
	if parsed3, _, err := parseManifestMap(t, m3); err != nil || parsed3.Capabilities == nil || len(parsed3.Capabilities) != 0 {
		t.Fatalf("empty capabilities parse = %+v, %v", parsed3, err)
	}
	// Incompatible serverApi is syntactically valid for later installation/enable checks.
	m4 := manifestMapForTest(t)
	m4["serverApi"] = ">=2 <3"
	if parsed4, _, err := parseManifestMap(t, m4); err != nil || parsed4.ServerAPI != ">=2 <3" {
		t.Fatalf("incompatible serverApi parse = %+v, %v", parsed4, err)
	}
}

func TestParseManifestInvalid(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   string // optional message substring
	}{
		{"empty", func(m map[string]any) {
			for k := range m {
				delete(m, k)
			}
		}, "manifestVersion"},
		{"version", func(m map[string]any) { m["manifestVersion"] = 2 }, "manifestVersion"},
		{"version_type", func(m map[string]any) { m["manifestVersion"] = "1" }, "manifestVersion"},
		{"missing_id", func(m map[string]any) { delete(m, "id") }, "id"},
		{"bad_id_slash", func(m map[string]any) { m["id"] = "a/b" }, "id"},
		{"bad_id_dot", func(m map[string]any) { m["id"] = ".." }, "id"},
		{"bad_id_backslash", func(m map[string]any) { m["id"] = `a\b` }, "id"},
		{"blank_id", func(m map[string]any) { m["id"] = "   " }, "id"},
		{"missing_name", func(m map[string]any) { delete(m, "name") }, "name"},
		{"blank_name", func(m map[string]any) { m["name"] = " " }, "name"},
		{"missing_version", func(m map[string]any) { delete(m, "version") }, "version"},
		{"bad_version", func(m map[string]any) { m["version"] = "1.0" }, "version"},
		{"missing_serverApi", func(m map[string]any) { delete(m, "serverApi") }, "serverApi"},
		{"bad_serverApi", func(m map[string]any) { m["serverApi"] = ">=" }, "serverApi"},
		{"capabilities_type", func(m map[string]any) { m["capabilities"] = "foo.v1" }, "capabilities"},
		{"capability_empty", func(m map[string]any) { m["capabilities"] = []any{""} }, "capability"},
		{"capability_no_version", func(m map[string]any) { m["capabilities"] = []any{"foo"} }, "capability"},
		{"capability_reserved", func(m map[string]any) { m["capabilities"] = []any{"platform.v1"} }, "reserved"},
		{"capability_admin_reserved", func(m map[string]any) { m["capabilities"] = []any{"platform.admin.v1"} }, "reserved"},
		{"capability_duplicate", func(m map[string]any) { m["capabilities"] = []any{"foo.v1", "foo.v1"} }, "duplicate"},
		{"missing_permissions", func(m map[string]any) { delete(m, "permissions") }, "permissions"},
		{"permissions_null", func(m map[string]any) { m["permissions"] = nil }, "permissions"},
		{"permissions_unknown_key", func(m map[string]any) { m["permissions"] = map[string]any{"filesystem": true, "root": true} }, "permission"},
		{"permissions_array", func(m map[string]any) { m["permissions"] = []any{} }, "permissions"},
		{"missing_runtime", func(m map[string]any) { delete(m, "runtime") }, "runtime"},
		{"runtime_type_container", func(m map[string]any) { m["runtime"].(map[string]any)["type"] = "container" }, "runtime.type"},
		{"runtime_type_missing", func(m map[string]any) { delete(m["runtime"].(map[string]any), "type") }, "runtime.type"},
		{"missing_command", func(m map[string]any) { delete(m["runtime"].(map[string]any), "command") }, "runtime.command"},
		{"command_absolute", func(m map[string]any) { m["runtime"].(map[string]any)["command"] = "/bin/sh" }, "runtime.command"},
		{"command_escape", func(m map[string]any) { m["runtime"].(map[string]any)["command"] = "bin/../../x" }, "runtime.command"},
		{"command_outside_bin", func(m map[string]any) { m["runtime"].(map[string]any)["command"] = "client/tool" }, "runtime.command"},
		{"args_type", func(m map[string]any) { m["runtime"].(map[string]any)["args"] = "x" }, "runtime.args"},
		{"env_type", func(m map[string]any) { m["runtime"].(map[string]any)["env"] = []string{"A=1"} }, "runtime.env"},
		{"env_bad_name", func(m map[string]any) { m["runtime"].(map[string]any)["env"] = map[string]any{"BAD-NAME": "x"} }, "runtime.env"},
		{"workdir_absolute", func(m map[string]any) { m["runtime"].(map[string]any)["workDir"] = "/tmp" }, "workDir"},
		{"workdir_escape", func(m map[string]any) { m["runtime"].(map[string]any)["workDir"] = "../outside" }, "workDir"},
		{"hostapi_type", func(m map[string]any) { m["hostApi"] = "session.get" }, "hostApi"},
		{"hostapi_empty", func(m map[string]any) { m["hostApi"] = []any{""} }, "hostApi"},
		{"hostapi_wildcard", func(m map[string]any) { m["hostApi"] = []any{"*"} }, "hostApi"},
		{"hostapi_duplicate", func(m map[string]any) { m["hostApi"] = []any{"session.get", "session.get"} }, "hostApi"},
		{"limits_array", func(m map[string]any) { m["limits"] = []any{} }, "limits"},
		{"clientext_webview", func(m map[string]any) {
			m["clientExtension"] = map[string]any{"mode": "webview", "entry": "client/index.html"}
		}, "P1"},
		{"clientext_native", func(m map[string]any) {
			m["clientExtension"] = map[string]any{"mode": "native", "entry": "client/index.html"}
		}, "P1"},
		{"clientext_unknown_mode", func(m map[string]any) {
			m["clientExtension"] = map[string]any{"mode": "magic", "entry": "client/index.html"}
		}, "mode"},
		{"clientext_missing_entry", func(m map[string]any) { m["clientExtension"] = map[string]any{"mode": "web"} }, "entry"},
		{"clientext_entry_outside", func(m map[string]any) { m["clientExtension"] = map[string]any{"mode": "web", "entry": "bin/plugin"} }, "clientExtension.entry"},
		{"clientext_entry_escape", func(m map[string]any) {
			m["clientExtension"] = map[string]any{"mode": "web", "entry": "client/../../x"}
		}, "clientExtension.entry"},
		{"clientext_bad_clientApi", func(m map[string]any) {
			m["clientExtension"] = map[string]any{"mode": "web", "entry": "client/index.html", "clientApi": "nonsense"}
		}, "clientApi"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := manifestMapForTest(t)
			tc.mutate(m)
			_, _, err := parseManifestMap(t, m)
			if err == nil {
				t.Fatal("ParseManifest succeeded, want error")
			}
			if code := ErrorCode(err); code != CodeInvalidManifest {
				t.Fatalf("code = %q, want %q (err=%v)", code, CodeInvalidManifest, err)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
	if _, _, err := ParseManifest([]byte("not json")); ErrorCode(err) != CodeInvalidManifest {
		t.Fatalf("invalid JSON code = %v", err)
	}
	// Too-large manifests are rejected.
	if _, _, err := ParseManifest(make([]byte, MaxManifestBytes+1)); ErrorCode(err) != CodeInvalidManifest {
		t.Fatalf("oversized manifest error = %v", err)
	}
}

func TestManifestMatchesIndexVersion(t *testing.T) {
	spec := newPackageSpec("dev.example.foo", "1.0.0", "foo.v1", "foo.v2")
	spec.add("client/index.html", 0o644, []byte("<html></html>"))
	spec.manifest["permissions"] = map[string]any{"filesystem": []string{"workspace"}}
	spec.manifest["clientExtension"] = map[string]any{"mode": "web", "entry": "client/index.html", "version": "0.1.0", "clientApi": ">=1 <2"}
	manifest, _, err := ParseManifest(spec.manifestBytes(t))
	if err != nil {
		t.Fatal(err)
	}
	rawExt := func(ext *ClientExtension) *ClientExtension { return ext }
	_ = rawExt
	perms, _ := canonicalPermissions(manifest.Permissions)
	iv := indexVersion{
		Version: manifest.Version, ServerAPI: manifest.ServerAPI,
		Capabilities:    []string{"foo.v2", "foo.v1"}, // set equality, order differs
		HostAPI:         append([]string(nil), manifest.HostAPI...),
		Permissions:     perms,
		ClientExtension: manifest.ClientExtension,
	}
	if err := manifestMatchesVersion(manifest, "dev.example.foo", iv.Version, iv.ServerAPI, iv.Capabilities, iv.HostAPI, iv.Permissions, iv.ClientExtension); err != nil {
		t.Fatalf("matching manifest rejected: %v", err)
	}
	badExt := *manifest.ClientExtension
	badExt.Entry = "client/other.html"
	badPerms := json.RawMessage(`{"filesystem":["outside"]}`)
	cases := []struct {
		name string
		call func() error
	}{
		{"id", func() error {
			return manifestMatchesVersion(manifest, "other", iv.Version, iv.ServerAPI, iv.Capabilities, iv.HostAPI, iv.Permissions, iv.ClientExtension)
		}},
		{"version", func() error {
			return manifestMatchesVersion(manifest, "dev.example.foo", "9.9.9", iv.ServerAPI, iv.Capabilities, iv.HostAPI, iv.Permissions, iv.ClientExtension)
		}},
		{"serverApi", func() error {
			return manifestMatchesVersion(manifest, "dev.example.foo", iv.Version, ">=1.0.0 <2.0.0", iv.Capabilities, iv.HostAPI, iv.Permissions, iv.ClientExtension)
		}},
		{"capabilities", func() error {
			return manifestMatchesVersion(manifest, "dev.example.foo", iv.Version, iv.ServerAPI, []string{"foo.v1"}, iv.HostAPI, iv.Permissions, iv.ClientExtension)
		}},
		{"hostApi", func() error {
			return manifestMatchesVersion(manifest, "dev.example.foo", iv.Version, iv.ServerAPI, iv.Capabilities, []string{"session.get", "streams"}, iv.Permissions, iv.ClientExtension)
		}},
		{"permissions", func() error {
			return manifestMatchesVersion(manifest, "dev.example.foo", iv.Version, iv.ServerAPI, iv.Capabilities, iv.HostAPI, badPerms, iv.ClientExtension)
		}},
		{"clientExtension", func() error {
			return manifestMatchesVersion(manifest, "dev.example.foo", iv.Version, iv.ServerAPI, iv.Capabilities, iv.HostAPI, iv.Permissions, &badExt)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if err == nil || ErrorCode(err) != CodeInvalidManifest {
				t.Fatalf("mismatch error = %v, want invalid_manifest", err)
			}
		})
	}
}
