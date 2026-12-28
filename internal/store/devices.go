package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"platform/internal/auth"
)

// validatePublicKey 要求 publicKey 是非空 JSON 对象（如 JWK）。对象内部的
// 字段语义（kty/crv/x/y、不得含私钥 d 等）由 auth 层校验；这里只守住
// 持久化文件的基本形状，避免把 null/数组/字符串/空对象当成公钥反复加载。
func validatePublicKey(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("publicKey is required")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return fmt.Errorf("publicKey must be a JSON object: %v", err)
	}
	if obj == nil {
		return errors.New("publicKey must be a JSON object")
	}
	if len(obj) == 0 {
		return errors.New("publicKey must not be an empty JSON object")
	}
	return nil
}

// validateDevice 校验单条设备记录：deviceId 非空、publicKey 为非空 JSON
// 对象、createdAtMs > 0；lastSeenMs/revokedAtMs 允许缺省/0，但不能为负。
func validateDevice(device auth.Device) error {
	if strings.TrimSpace(device.DeviceID) == "" {
		return errors.New("deviceId is required")
	}
	if device.CreatedAtMs <= 0 {
		return errors.New("createdAtMs must be positive")
	}
	if device.LastSeenMs < 0 {
		return errors.New("lastSeenMs must not be negative")
	}
	if device.RevokedAtMs < 0 {
		return errors.New("revokedAtMs must not be negative")
	}
	// P0 records may omit role (empty means legacy operator, normalized by
	// internal/auth on load). Any present role must be an exact supported value;
	// unknown values are rejected instead of coerced.
	if device.Role != "" && !auth.ValidRole(string(device.Role)) {
		return fmt.Errorf("role %q is unsupported", string(device.Role))
	}
	if err := validatePublicKey(device.PublicKey); err != nil {
		return err
	}
	return nil
}

// validateDevices 校验整个设备列表并拒绝重复 deviceId。空列表合法。
func validateDevices(devices []auth.Device) error {
	seen := make(map[string]struct{}, len(devices))
	for i := range devices {
		if err := validateDevice(devices[i]); err != nil {
			return fmt.Errorf("device %d: %w", i, err)
		}
		if _, dup := seen[devices[i].DeviceID]; dup {
			return fmt.Errorf("device %d: duplicate deviceId", i)
		}
		seen[devices[i].DeviceID] = struct{}{}
	}
	return nil
}

// LoadDevices 读取并解析 <stateDir>/devices.json。
//
// 文件不存在（或状态目录尚不存在）时返回包装了 auth.ErrDevicesNotFound
// 的错误；损坏 JSON、非数组、非 UTF-8、非法设备字段返回其它明确错误，
// 不返回 ErrDevicesNotFound，也不清空/改写文件。空数组返回非 nil 空切片。
func (s *Store) LoadDevices() ([]auth.Device, error) {
	stateDir, err := s.stateDirPath()
	if err != nil {
		return nil, err
	}
	if err := checkExistingDir(stateDir, "state directory"); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("store: load devices: %w", auth.ErrDevicesNotFound)
		}
		return nil, fmt.Errorf("store: load devices: %w", err)
	}

	raw, err := readRegularFile(filepath.Join(stateDir, "devices.json"), "devices file")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("store: load devices: %w", auth.ErrDevicesNotFound)
		}
		return nil, fmt.Errorf("store: load devices: %w", err)
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("store: load devices: devices file is not valid UTF-8")
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("store: load devices: devices file must contain a JSON array")
	}

	var devices []auth.Device
	if err := json.Unmarshal(trimmed, &devices); err != nil {
		return nil, fmt.Errorf("store: load devices: invalid JSON: %v", err)
	}
	if devices == nil {
		// 空数组必须返回非 nil 空切片，和“文件缺失”区分。
		devices = []auth.Device{}
	}
	if err := validateDevices(devices); err != nil {
		return nil, fmt.Errorf("store: load devices: %w", err)
	}
	return devices, nil
}

// SaveDevices 校验并原子写入 <stateDir>/devices.json。
//
// nil 切片写成 []（不是 null）；每条记录必须基本合法；撤销记录及其
// revokedAtMs/lastSeenMs 字段原样保留。目录/文件权限与原子性同 SaveState。
func (s *Store) SaveDevices(devices []auth.Device) error {
	stateDir, err := s.stateDirPath()
	if err != nil {
		return err
	}
	out := devices
	if out == nil {
		out = []auth.Device{}
	}
	if err := validateDevices(out); err != nil {
		return fmt.Errorf("store: save devices: %w", err)
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("store: save devices: encode: %v", err)
	}
	data = append(data, '\n')

	if err := ensurePrivateDir(stateDir, "state directory"); err != nil {
		return fmt.Errorf("store: save devices: %w", err)
	}
	if err := writeFileAtomic(stateDir, filepath.Join(stateDir, "devices.json"), data, "devices file"); err != nil {
		return fmt.Errorf("store: save devices: %w", err)
	}
	return nil
}
