package pluginmgr

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode/utf8"
)

// MaxManifestBytes bounds a manifest document.
const MaxManifestBytes = 256 << 10

// Manifest is the frozen manifest v1 shape used by external plugin packages.
// Warnings (ignored unknown fields) are not serialized.
type Manifest struct {
	ManifestVersion int              `json:"manifestVersion"`
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	Version         string           `json:"version"`
	Description     string           `json:"description,omitempty"`
	License         string           `json:"license,omitempty"`
	ServerAPI       string           `json:"serverApi"`
	Capabilities    []string         `json:"capabilities"`
	Runtime         RuntimeManifest  `json:"runtime"`
	Permissions     Permissions      `json:"permissions"`
	HostAPI         []string         `json:"hostApi"`
	Limits          json.RawMessage  `json:"limits,omitempty"`
	ClientExtension *ClientExtension `json:"clientExtension,omitempty"`

	Warnings []string `json:"-"`
}

// Permissions maps an allowed manifest permission key to its raw JSON value.
// Values are declarations only in P1 (not OS isolation).
type Permissions map[string]json.RawMessage

// RuntimeManifest is the P1 process runtime declaration.
type RuntimeManifest struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	WorkDir string            `json:"workDir,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// ClientExtension is the optional client-side extension declaration. P1 only
// supports declarative/web modes; entry is relative to the package client/ dir.
type ClientExtension struct {
	Version     string                     `json:"version,omitempty"`
	Mode        string                     `json:"mode"`
	Entry       string                     `json:"entry"`
	ClientAPI   string                     `json:"clientApi,omitempty"`
	Permissions map[string]json.RawMessage `json:"permissions,omitempty"`
	HostAPI     []string                   `json:"hostApi,omitempty"`
}

var allowedPermissionKeys = map[string]bool{
	"filesystem":        true,
	"devices":           true,
	"network":           true,
	"clipboard":         true,
	"screenCapture":     true,
	"inputInjection":    true,
	"persistentStorage": true,
}

var allowedTopManifestKeys = map[string]bool{
	"manifestVersion": true, "id": true, "name": true, "version": true,
	"description": true, "license": true, "serverApi": true,
	"capabilities": true, "runtime": true, "permissions": true,
	"hostApi": true, "limits": true, "clientExtension": true,
}

var reservedCapabilities = map[string]bool{
	"platform.v1":       true,
	"platform.admin.v1": true,
}

// ParseManifest parses and validates one manifest v1 document. Unknown
// top-level fields are ignored and recorded in Manifest.Warnings. Unknown
// permission keys, unsupported runtime.type and unsupported clientExtension
// modes are rejected rather than guessed.
func ParseManifest(data []byte) (*Manifest, []string, error) {
	if len(data) == 0 {
		return nil, nil, pluginError(CodeInvalidManifest, "manifest is empty")
	}
	if len(data) > MaxManifestBytes {
		return nil, nil, pluginError(CodeInvalidManifest, "manifest is too large")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil || top == nil {
		return nil, nil, pluginError(CodeInvalidManifest, "manifest is not a valid JSON object")
	}
	m := &Manifest{}
	warnings := make([]string, 0)

	unknown := make([]string, 0)
	for k := range top {
		if !allowedTopManifestKeys[k] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	for _, k := range unknown {
		warnings = append(warnings, fmt.Sprintf("unknown manifest field %q ignored", k))
	}

	mustString := func(key string, dst *string) error {
		raw, ok := top[key]
		if !ok {
			return pluginError(CodeInvalidManifest, "missing "+key)
		}
		if err := decodeStrictString(raw, dst); err != nil {
			return pluginError(CodeInvalidManifest, key+" must be a string")
		}
		return nil
	}
	optString := func(key string, dst *string) error {
		raw, ok := top[key]
		if !ok {
			return nil
		}
		if err := decodeStrictString(raw, dst); err != nil {
			return pluginError(CodeInvalidManifest, key+" must be a string")
		}
		return nil
	}

	rawVersion, ok := top["manifestVersion"]
	if !ok {
		return nil, nil, pluginError(CodeInvalidManifest, "missing manifestVersion")
	}
	if err := decodeStrictInt(rawVersion, &m.ManifestVersion); err != nil {
		return nil, nil, pluginError(CodeInvalidManifest, "manifestVersion must be an integer")
	}
	if m.ManifestVersion != 1 {
		return nil, nil, pluginError(CodeInvalidManifest, "manifestVersion must be 1")
	}
	if err := mustString("id", &m.ID); err != nil {
		return nil, nil, err
	}
	if err := validatePluginID(m.ID); err != nil {
		return nil, nil, pluginError(CodeInvalidManifest, "invalid plugin id")
	}
	if err := mustString("name", &m.Name); err != nil {
		return nil, nil, err
	}
	if err := validateDisplayName(m.Name); err != nil {
		return nil, nil, pluginError(CodeInvalidManifest, "invalid name")
	}
	if err := mustString("version", &m.Version); err != nil {
		return nil, nil, err
	}
	if _, err := ParseSemver(m.Version); err != nil {
		return nil, nil, pluginError(CodeInvalidManifest, "invalid version")
	}
	if err := optString("description", &m.Description); err != nil {
		return nil, nil, err
	}
	if err := optString("license", &m.License); err != nil {
		return nil, nil, err
	}
	if strings.ContainsRune(m.Description, 0) || strings.ContainsRune(m.License, 0) || !utf8.ValidString(m.Description) || !utf8.ValidString(m.License) {
		return nil, nil, pluginError(CodeInvalidManifest, "invalid optional text field")
	}
	if err := mustString("serverApi", &m.ServerAPI); err != nil {
		return nil, nil, err
	}
	if err := ValidateVersionRange(m.ServerAPI); err != nil {
		return nil, nil, pluginError(CodeInvalidManifest, "invalid serverApi range")
	}

	// capabilities (optional; P1 enable requires at least one).
	if raw, ok := top["capabilities"]; ok {
		var caps []string
		if err := decodeStrictStringArray(raw, &caps); err != nil {
			return nil, nil, pluginError(CodeInvalidManifest, "capabilities must be a string array")
		}
		m.Capabilities = caps
	} else {
		m.Capabilities = []string{}
	}
	if err := validateCapabilityList(m.Capabilities); err != nil {
		return nil, nil, err
	}

	// runtime.
	rawRuntime, ok := top["runtime"]
	if !ok {
		return nil, nil, pluginError(CodeInvalidManifest, "missing runtime")
	}
	if err := parseRuntime(rawRuntime, &m.Runtime); err != nil {
		return nil, nil, err
	}

	// permissions (required object; empty object allowed).
	rawPerms, ok := top["permissions"]
	if !ok {
		return nil, nil, pluginError(CodeInvalidManifest, "missing permissions")
	}
	perms, err := parsePermissions(rawPerms, true)
	if err != nil {
		return nil, nil, err
	}
	m.Permissions = perms

	// hostApi (optional array).
	if raw, ok := top["hostApi"]; ok {
		var list []string
		if err := decodeStrictStringArray(raw, &list); err != nil {
			return nil, nil, pluginError(CodeInvalidManifest, "hostApi must be a string array")
		}
		if err := validateHostAPIList(list); err != nil {
			return nil, nil, err
		}
		m.HostAPI = list
	} else {
		m.HostAPI = []string{}
	}

	// limits (optional object; not implemented as a limit override in P1).
	if raw, ok := top["limits"]; ok {
		if err := validateJSONObject(raw); err != nil {
			return nil, nil, pluginError(CodeInvalidManifest, "limits must be a JSON object")
		}
		m.Limits = append(json.RawMessage(nil), raw...)
	}

	// clientExtension (optional; only declarative/web in P1).
	if raw, ok := top["clientExtension"]; ok {
		ext, err := parseClientExtension(raw)
		if err != nil {
			return nil, nil, err
		}
		m.ClientExtension = ext
	}

	m.Warnings = warnings
	return m, append([]string(nil), warnings...), nil
}

func decodeStrictString(raw json.RawMessage, dst *string) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '"' {
		return errors.New("not a string")
	}
	return json.Unmarshal(trimmed, dst)
}

func decodeStrictInt(raw json.RawMessage, dst *int) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("not an integer")
	}
	return json.Unmarshal(trimmed, dst)
}

func decodeStrictStringArray(raw json.RawMessage, dst *[]string) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '[' {
		return errors.New("not an array")
	}
	var out []string
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return err
	}
	*dst = out
	return nil
}

func validateDisplayName(name string) error {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name {
		return errors.New("empty or untrimmed name")
	}
	if !utf8.ValidString(name) || strings.ContainsRune(name, 0) || len([]rune(name)) > 256 {
		return errors.New("invalid name")
	}
	return nil
}

func parseRuntime(raw json.RawMessage, out *RuntimeManifest) error {
	if err := validateJSONObject(raw); err != nil {
		return pluginError(CodeInvalidManifest, "runtime must be a JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return pluginError(CodeInvalidManifest, "runtime must be a JSON object")
	}
	rawType, ok := fields["type"]
	if !ok {
		return pluginError(CodeInvalidManifest, "runtime.type is required")
	}
	if err := decodeStrictString(rawType, &out.Type); err != nil {
		return pluginError(CodeInvalidManifest, "runtime.type must be a string")
	}
	if out.Type != "process" {
		return pluginError(CodeInvalidManifest, "runtime.type must be process in P1")
	}
	rawCmd, ok := fields["command"]
	if !ok {
		return pluginError(CodeInvalidManifest, "runtime.command is required")
	}
	if err := decodeStrictString(rawCmd, &out.Command); err != nil {
		return pluginError(CodeInvalidManifest, "runtime.command must be a string")
	}
	clean, err := normalizePackagePath(out.Command, false)
	if err != nil || !strings.HasPrefix(clean, "bin/") || len(clean) <= len("bin/") {
		return pluginError(CodeInvalidManifest, "runtime.command must be a relative path under bin/")
	}
	out.Command = clean
	if rawArgs, ok := fields["args"]; ok {
		var args []string
		if err := decodeStrictStringArray(rawArgs, &args); err != nil {
			return pluginError(CodeInvalidManifest, "runtime.args must be a string array")
		}
		for _, a := range args {
			if strings.ContainsRune(a, 0) || !utf8.ValidString(a) {
				return pluginError(CodeInvalidManifest, "runtime.args contains invalid text")
			}
		}
		out.Args = args
	}
	if rawEnv, ok := fields["env"]; ok {
		if err := validateJSONObject(rawEnv); err != nil {
			return pluginError(CodeInvalidManifest, "runtime.env must be an object")
		}
		var env map[string]string
		if err := json.Unmarshal(rawEnv, &env); err != nil {
			return pluginError(CodeInvalidManifest, "runtime.env must map strings to strings")
		}
		if len(env) > 256 {
			return pluginError(CodeInvalidManifest, "runtime.env has too many entries")
		}
		for k, v := range env {
			if !validEnvName(k) || strings.ContainsRune(v, 0) || !utf8.ValidString(v) {
				return pluginError(CodeInvalidManifest, "runtime.env contains invalid entries")
			}
		}
		out.Env = env
	}
	if rawWorkDir, ok := fields["workDir"]; ok {
		if err := decodeStrictString(rawWorkDir, &out.WorkDir); err != nil {
			return pluginError(CodeInvalidManifest, "runtime.workDir must be a string")
		}
		if out.WorkDir != "" {
			clean, err := normalizePackagePath(out.WorkDir, true)
			if err != nil {
				return pluginError(CodeInvalidManifest, "runtime.workDir must be a relative path inside the package")
			}
			out.WorkDir = clean
		}
	}
	return nil
}

func validEnvName(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

func parsePermissions(raw json.RawMessage, restrictKeys bool) (Permissions, error) {
	if err := validateJSONObject(raw); err != nil {
		return nil, pluginError(CodeInvalidManifest, "permissions must be a JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, pluginError(CodeInvalidManifest, "permissions must be a JSON object")
	}
	out := make(Permissions, len(fields))
	for k, v := range fields {
		if restrictKeys && !allowedPermissionKeys[k] {
			return nil, pluginError(CodeInvalidManifest, "unknown permission key")
		}
		if k == "" || strings.ContainsRune(k, 0) || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return nil, pluginError(CodeInvalidManifest, "invalid permission entry")
		}
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out, nil
}

func parseClientExtension(raw json.RawMessage) (*ClientExtension, error) {
	if err := validateJSONObject(raw); err != nil {
		return nil, pluginError(CodeInvalidManifest, "clientExtension must be a JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, pluginError(CodeInvalidManifest, "clientExtension must be a JSON object")
	}
	ext := &ClientExtension{}
	rawMode, ok := fields["mode"]
	if !ok {
		return nil, pluginError(CodeInvalidManifest, "clientExtension.mode is required")
	}
	if err := decodeStrictString(rawMode, &ext.Mode); err != nil {
		return nil, pluginError(CodeInvalidManifest, "clientExtension.mode must be a string")
	}
	switch ext.Mode {
	case "declarative", "web":
	case "webview", "native":
		return nil, pluginError(CodeInvalidManifest, "clientExtension.mode is not supported in P1")
	default:
		return nil, pluginError(CodeInvalidManifest, "unknown clientExtension.mode")
	}
	rawEntry, ok := fields["entry"]
	if !ok {
		return nil, pluginError(CodeInvalidManifest, "clientExtension.entry is required")
	}
	if err := decodeStrictString(rawEntry, &ext.Entry); err != nil {
		return nil, pluginError(CodeInvalidManifest, "clientExtension.entry must be a string")
	}
	clean, err := normalizePackagePath(ext.Entry, false)
	if err != nil || !strings.HasPrefix(clean, "client/") || len(clean) <= len("client/") {
		return nil, pluginError(CodeInvalidManifest, "clientExtension.entry must be under client/")
	}
	ext.Entry = clean
	if rawVersion, ok := fields["version"]; ok {
		if err := decodeStrictString(rawVersion, &ext.Version); err != nil {
			return nil, pluginError(CodeInvalidManifest, "clientExtension.version must be a string")
		}
		if ext.Version != "" {
			if _, err := ParseSemver(ext.Version); err != nil {
				return nil, pluginError(CodeInvalidManifest, "clientExtension.version is invalid")
			}
		}
	}
	if rawAPI, ok := fields["clientApi"]; ok {
		if err := decodeStrictString(rawAPI, &ext.ClientAPI); err != nil {
			return nil, pluginError(CodeInvalidManifest, "clientExtension.clientApi must be a string")
		}
		if ext.ClientAPI != "" {
			if err := ValidateVersionRange(ext.ClientAPI); err != nil {
				return nil, pluginError(CodeInvalidManifest, "clientExtension.clientApi is invalid")
			}
		}
	}
	if rawPerms, ok := fields["permissions"]; ok {
		perms, err := parseJSONObjectPermissive(rawPerms)
		if err != nil {
			return nil, pluginError(CodeInvalidManifest, "clientExtension.permissions must be a JSON object")
		}
		ext.Permissions = perms
	}
	if rawHostAPI, ok := fields["hostApi"]; ok {
		var list []string
		if err := decodeStrictStringArray(rawHostAPI, &list); err != nil {
			return nil, pluginError(CodeInvalidManifest, "clientExtension.hostApi must be a string array")
		}
		if err := validateHostAPIList(list); err != nil {
			return nil, err
		}
		ext.HostAPI = list
	}
	return ext, nil
}

func parseJSONObjectPermissive(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if err := validateJSONObject(raw); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		if k == "" || strings.ContainsRune(k, 0) || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return nil, errors.New("invalid extension permission entry")
		}
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out, nil
}

func validateJSONObject(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("not an object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return err
	}
	if obj == nil {
		return errors.New("null object")
	}
	return nil
}

func validateJSONObjectValue(raw json.RawMessage, dst *json.RawMessage) error {
	if err := validateJSONObject(raw); err != nil {
		return err
	}
	*dst = append(json.RawMessage(nil), bytes.TrimSpace(raw)...)
	return nil
}

// validatePluginID enforces a safe single path segment usable for store/data
// directories (same constraints as internal/pluginhost plus control-char
// rejection and a length bound).
func validatePluginID(id string) error {
	if id == "" || strings.TrimSpace(id) != id || id == "." || id == ".." {
		return errors.New("invalid plugin id")
	}
	if len(id) > 128 || !utf8.ValidString(id) {
		return errors.New("invalid plugin id")
	}
	for _, r := range id {
		if r == '/' || r == '\\' || r == 0 || r < 0x20 || r == 0x7f {
			return errors.New("invalid plugin id")
		}
	}
	return nil
}

func validateRepoID(id string) bool {
	if id == "" || len(id) > 256 || !utf8.ValidString(id) || id == "." || id == ".." {
		return false
	}
	for _, r := range id {
		if r <= 0x20 || r == 0x7f || r == '/' || r == '\\' || r == 0 {
			return false
		}
	}
	return true
}

func validateCapabilityID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return false
	}
	for i, p := range parts {
		if p == "" {
			return false
		}
		if i == len(parts)-1 {
			if len(p) < 2 || p[0] != 'v' {
				return false
			}
			for j := 1; j < len(p); j++ {
				if p[j] < '0' || p[j] > '9' {
					return false
				}
			}
			// Capability major version must be a positive integer.
			n := 0
			for j := 1; j < len(p); j++ {
				n = n*10 + int(p[j]-'0')
				if n > 1000000 {
					return false
				}
			}
			if n == 0 {
				return false
			}
			continue
		}
		for j := 0; j < len(p); j++ {
			c := p[j]
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
				continue
			}
			return false
		}
	}
	return true
}

func validateCapabilityList(caps []string) error {
	seen := make(map[string]bool, len(caps))
	for _, capID := range caps {
		if !validateCapabilityID(capID) {
			return pluginError(CodeInvalidManifest, "invalid capability id")
		}
		if reservedCapabilities[capID] {
			return pluginError(CodeInvalidManifest, "reserved capability id")
		}
		if seen[capID] {
			return pluginError(CodeInvalidManifest, "duplicate capability id")
		}
		seen[capID] = true
	}
	return nil
}

func validateHostAPIEntry(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			if i == 0 && !(c >= 'a' && c <= 'z') {
				return false
			}
			continue
		}
		return false
	}
	return !strings.Contains(s, "..")
}

func validateHostAPIList(list []string) error {
	seen := make(map[string]bool, len(list))
	for _, h := range list {
		if !validateHostAPIEntry(h) {
			return pluginError(CodeInvalidManifest, "invalid hostApi entry")
		}
		if seen[h] {
			return pluginError(CodeInvalidManifest, "duplicate hostApi entry")
		}
		seen[h] = true
	}
	return nil
}

// normalizePackagePath validates a slash-separated relative package path and
// returns its cleaned form. Absolute paths, backslashes, empty/./.. components
// (except an explicit single "." when allowDot is true) are rejected.
func normalizePackagePath(raw string, allowDot bool) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') || strings.HasPrefix(raw, "/") || path.IsAbs(raw) {
		return "", errors.New("invalid relative package path")
	}
	if strings.HasSuffix(raw, "/") {
		return "", errors.New("invalid relative package path")
	}
	if raw == "." {
		if allowDot {
			return ".", nil
		}
		return "", errors.New("invalid relative package path")
	}
	for _, part := range strings.Split(raw, "/") {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("invalid relative package path")
		}
	}
	clean := path.Clean(raw)
	if clean == "." || strings.HasPrefix(clean, "../") || clean == ".." || strings.HasPrefix(clean, "/") {
		return "", errors.New("invalid relative package path")
	}
	return clean, nil
}

// canonicalJSON returns compact JSON with map keys sorted (encoding/json does
// this for map[string]any).
func canonicalJSON(raw []byte) ([]byte, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

func canonicalPermissions(p Permissions) ([]byte, error) {
	if p == nil {
		p = Permissions{}
	}
	obj := make(map[string]any, len(p))
	for k, v := range p {
		var x any
		dec := json.NewDecoder(bytes.NewReader(v))
		dec.UseNumber()
		if err := dec.Decode(&x); err != nil {
			return nil, err
		}
		obj[k] = x
	}
	return json.Marshal(obj)
}

func canonicalExtension(ext *ClientExtension) ([]byte, error) {
	if ext == nil {
		return []byte("null"), nil
	}
	type extCanon struct {
		Version     string         `json:"version,omitempty"`
		Mode        string         `json:"mode"`
		Entry       string         `json:"entry"`
		ClientAPI   string         `json:"clientApi,omitempty"`
		Permissions map[string]any `json:"permissions,omitempty"`
		HostAPI     []string       `json:"hostApi,omitempty"`
	}
	out := extCanon{Version: ext.Version, Mode: ext.Mode, Entry: ext.Entry, ClientAPI: ext.ClientAPI}
	if len(ext.Permissions) > 0 {
		out.Permissions = make(map[string]any, len(ext.Permissions))
		for k, v := range ext.Permissions {
			var x any
			dec := json.NewDecoder(bytes.NewReader(v))
			dec.UseNumber()
			if err := dec.Decode(&x); err != nil {
				return nil, err
			}
			out.Permissions[k] = x
		}
	}
	if len(ext.HostAPI) > 0 {
		out.HostAPI = append([]string(nil), ext.HostAPI...)
		sort.Strings(out.HostAPI)
	}
	return json.Marshal(out)
}

func sortedCopy(list []string) []string {
	out := append([]string(nil), list...)
	sort.Strings(out)
	return out
}

func equalStringSet(a, b []string) bool {
	x := sortedCopy(a)
	y := sortedCopy(b)
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}
