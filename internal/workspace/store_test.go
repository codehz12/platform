package workspace

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSaveLoadRoundTripAndJSONShape(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	reg := mustSeedRegistry(t)
	before := reg.Clone()

	if err := Save(path, reg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !reflect.DeepEqual(reg, before) {
		t.Fatal("Save mutated the caller registry")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(raw), "\n") {
		t.Fatal("saved JSON lacks trailing newline")
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"schemaVersion", "revision", "defaultWorkspaceId", "workspaces", "pluginGrants"} {
		if _, ok := doc[key]; !ok {
			t.Fatalf("missing JSON key %q: %s", key, raw)
		}
	}
	ws := doc["workspaces"].([]any)[0].(map[string]any)
	wantWS := []string{"workspaceId", "label", "hostRoot", "scopes", "enabled", "legacy", "createdAtMs", "updatedAtMs"}
	if len(ws) != len(wantWS) {
		t.Fatalf("workspace keys = %v", ws)
	}
	for _, key := range wantWS {
		if _, ok := ws[key]; !ok {
			t.Fatalf("missing workspace key %q: %v", key, ws)
		}
	}
	if doc["schemaVersion"].(float64) != float64(SchemaVersion) || doc["revision"].(float64) != 1 ||
		doc["defaultWorkspaceId"] != LegacyWorkspaceID {
		t.Fatalf("doc header = %v", doc)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(loaded, before) {
		t.Fatalf("round trip mismatch:\nloaded=%+v\nwant=%+v", loaded, before)
	}
}

func TestSaveEmptyRegistryAndParentCreation(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a", "state", "workspaces.json")
	reg, err := NewLegacyRegistry("", "", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(path, reg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("created parent mode = %04o", info.Mode().Perm())
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Workspaces == nil || len(loaded.Workspaces) != 0 || loaded.DefaultWorkspaceID != "" ||
		loaded.PluginGrants == nil || len(loaded.PluginGrants) != 2 ||
		len(loaded.PluginGrants["fs"]) != 0 || len(loaded.PluginGrants["pty"]) != 0 {
		t.Fatalf("loaded empty registry = %+v", loaded)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `"workspaces": []`) || !strings.Contains(string(raw), `"pluginGrants": {`) ||
		!strings.Contains(string(raw), `"fs": {}`) || !strings.Contains(string(raw), `"pty": {}`) {
		t.Fatalf("empty registry should encode arrays/maps, got: %s", raw)
	}
}

func TestLoadMissingCorruptAndInvalid(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "workspaces.json")
	if _, err := Load(missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing Load error = %v, want ErrNotFound", err)
	}
	if _, err := Load(""); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("empty path Load error = %v", err)
	}

	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"invalid json", []byte("{not json"), "invalid JSON"},
		{"invalid utf8", []byte{0xff, 0xfe}, "UTF-8"},
		{"wrong schema", []byte(`{"schemaVersion":2,"revision":1,"defaultWorkspaceId":"","workspaces":[],"pluginGrants":{}}`), "schemaVersion"},
		{"null", []byte("null"), "schemaVersion"},
		{"trailing data", []byte(`{"schemaVersion":1} trailing`), "invalid JSON"},
		{"invalid default", []byte(`{"schemaVersion":1,"revision":1,"defaultWorkspaceId":"ws-x","workspaces":[],"pluginGrants":{}}`), "defaultWorkspaceId"},
		{"duplicate root", []byte(`{"schemaVersion":1,"revision":1,"defaultWorkspaceId":"ws-a","workspaces":[` +
			`{"workspaceId":"ws-a","label":"A","hostRoot":"/x","scopes":[],"enabled":true,"createdAtMs":1,"updatedAtMs":1},` +
			`{"workspaceId":"ws-b","label":"B","hostRoot":"/x","scopes":[],"enabled":true,"createdAtMs":1,"updatedAtMs":1}],"pluginGrants":{}}`), "duplicates"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "workspaces.json")
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want %q", err, tc.want)
			}
			if errors.Is(err, ErrNotFound) {
				t.Fatalf("invalid file must not be ErrNotFound: %v", err)
			}
			// Load never modifies the file.
			after, rerr := os.ReadFile(path)
			if rerr != nil || !reflect.DeepEqual(after, tc.data) {
				t.Fatalf("Load changed invalid file: %q, %v", after, rerr)
			}
		})
	}
}

func TestSaveRejectsInvalidWithoutReplacingExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	valid := mustSeedRegistry(t)
	if err := Save(path, valid); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bad := valid.Clone()
	bad.SchemaVersion = 99
	if err := Save(path, bad); err == nil {
		t.Fatal("Save accepted invalid registry")
	}
	after, err := os.ReadFile(path)
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatal("failed Save replaced or damaged existing registry")
	}
	if err := Save(path, nil); err == nil {
		t.Fatal("Save accepted nil registry")
	}
	if after, _ = os.ReadFile(path); !reflect.DeepEqual(after, before) {
		t.Fatal("Save(nil) damaged existing registry")
	}
	// Existing target as directory: rename fails and temp file is cleaned.
	dirTarget := filepath.Join(dir, "target-dir")
	if err := os.Mkdir(dirTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Save(dirTarget, valid); err == nil {
		t.Fatal("Save over a directory unexpectedly succeeded")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".target-dir.") || strings.HasPrefix(entry.Name(), ".workspaces.json.") {
			t.Fatalf("temporary file leaked: %s", entry.Name())
		}
	}
}

func TestSaveRejectsBadParentAndPath(t *testing.T) {
	root := t.TempDir()
	reg := mustSeedRegistry(t)
	target := filepath.Join(root, "workspaces.json")
	if err := Save(target, reg); err != nil {
		t.Fatal(err)
	}
	// A symlink parent is rejected (state directory must be a real directory).
	realDir := filepath.Join(root, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := Save(filepath.Join(linkDir, "workspaces.json"), reg); err == nil {
		t.Fatal("Save through symlink parent succeeded")
	}
	parentFile := filepath.Join(root, "file-parent")
	if err := os.WriteFile(parentFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(filepath.Join(parentFile, "workspaces.json"), reg); err == nil {
		t.Fatal("Save under file parent succeeded")
	}
	if err := Save("", reg); err == nil {
		t.Fatal("Save with empty path succeeded")
	}
}

func TestLoadDoesNotTreatDirectoryAsNotFound(t *testing.T) {
	dir := t.TempDir()
	_, err := Load(dir)
	if err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotFound) {
		t.Fatalf("Load(directory) error = %v", err)
	}
}
