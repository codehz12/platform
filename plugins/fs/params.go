package fs

import (
	"encoding/json"
	"math"
	"strconv"
)

// toInt64 接受任意 Go 整数类型、float64（须为整数值）与 json.Number；
// 非整数、NaN/Inf、越界返回 false。
func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int8:
		return int64(n), true
	case int16:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case uint:
		if uint64(n) > math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	case uint8:
		return int64(n), true
	case uint16:
		return int64(n), true
	case uint32:
		return int64(n), true
	case uint64:
		if n > math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	case float32:
		return floatToInt64(float64(n))
	case float64:
		return floatToInt64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
		f, err := strconv.ParseFloat(string(n), 64)
		if err != nil {
			return 0, false
		}
		return floatToInt64(f)
	default:
		return 0, false
	}
}

func floatToInt64(f float64) (int64, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, false
	}
	// 2^63 不能精确表示为 int64 上界；用 >= 2^63 判断正向越界。
	if f < -9223372036854775808.0 || f >= 9223372036854775808.0 {
		return 0, false
	}
	return int64(f), true
}

// paramPath 读取必填路径；缺失/非字符串/非法格式均按路径规则返回错误。
func paramPath(params map[string]any, key string) (string, error) {
	v, ok := params[key]
	if !ok || v == nil {
		return "", errInvalidPath()
	}
	s, ok := v.(string)
	if !ok {
		return "", errInvalidPath()
	}
	return normalizePath(s)
}

// paramOptInt64 读取可选整数；present=false 表示未提供或为 null。
func paramOptInt64(params map[string]any, key string) (val int64, present bool, ok bool) {
	v, exists := params[key]
	if !exists || v == nil {
		return 0, false, true
	}
	n, good := toInt64(v)
	if !good {
		return 0, true, false
	}
	return n, true, true
}

func paramRequiredInt64(params map[string]any, key string) (int64, error) {
	v, exists := params[key]
	if !exists || v == nil {
		return 0, errInvalidArgument()
	}
	n, ok := toInt64(v)
	if !ok {
		return 0, errInvalidArgument()
	}
	return n, nil
}

// paramBool 读取可选布尔值；类型不符返回 fs.invalid_argument。
func paramBool(params map[string]any, key string, def bool) (bool, error) {
	v, exists := params[key]
	if !exists || v == nil {
		return def, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, errInvalidArgument()
	}
	return b, nil
}

// paramOptString 读取可选字符串；present=false 表示未提供或为 null；非字符串 ok=false。
func paramOptString(params map[string]any, key string) (val string, present bool, ok bool) {
	v, exists := params[key]
	if !exists || v == nil {
		return "", false, true
	}
	s, good := v.(string)
	if !good {
		return "", true, false
	}
	return s, true, true
}

// paramRequiredString 读取必填字符串（用于 uploadId）。
func paramRequiredString(params map[string]any, key string) (string, error) {
	v, exists := params[key]
	if !exists || v == nil {
		return "", errInvalidArgument()
	}
	s, ok := v.(string)
	if !ok {
		return "", errInvalidArgument()
	}
	return s, nil
}
