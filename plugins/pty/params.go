package pty

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"platform/pkg/pluginkit"
)

// dimension 解析 cols/rows 参数。params 为空/缺失且 required=false 时返回默认值；
// 缺失且 required=true、类型非整数、值不在 1..1000 均返回 pty.invalid_size。
func dimension(params map[string]any, key string, required bool, def int) (int, bool, *pluginkit.Error) {
	raw, ok := params[key]
	if !ok {
		if required {
			return 0, false, errInvalidSize("pty: " + key + " is required and must be an integer between 1 and 1000")
		}
		return def, false, nil
	}
	n, ok := toInt(raw)
	if !ok || n < minDimension || n > maxDimension {
		return 0, true, errInvalidSize("pty: " + key + " must be an integer between 1 and 1000")
	}
	return n, true, nil
}

// toInt 接受由 JSON 解码产生的 float64/json.Number 以及 Go 整数类型；非整数值
// （NaN/Inf/小数）、越出 int 表示范围的值与其它类型都返回 false。
func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int8:
		return int(x), true
	case int16:
		return int(x), true
	case int32:
		return int(x), true
	case int64:
		if int64(int(x)) != x {
			return 0, false
		}
		return int(x), true
	case uint:
		if uint64(x) > uint64(maxInt()) {
			return 0, false
		}
		return int(x), true
	case uint8:
		return int(x), true
	case uint16:
		return int(x), true
	case uint32:
		return int(x), true
	case uint64:
		if x > uint64(maxInt()) {
			return 0, false
		}
		return int(x), true
	case uintptr:
		if uint64(x) > uint64(maxInt()) {
			return 0, false
		}
		return int(x), true
	case float32:
		return floatToInt(float64(x))
	case float64:
		return floatToInt(x)
	case json.Number:
		s := string(x)
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			if int64(int(i)) != i {
				return 0, false
			}
			return int(i), true
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, false
		}
		return floatToInt(f)
	default:
		return 0, false
	}
}

func maxInt() int {
	return int(^uint(0) >> 1)
}

func floatToInt(f float64) (int, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, false
	}
	// 维度上限为 1000，超出此范围的浮点值不可能是合法维度；范围收窄也避免
	// 平台相关的 int 溢出。
	if f < -1e9 || f > 1e9 {
		return 0, false
	}
	return int(f), true
}

// cwdParam 读取 create 的 cwd 参数：缺省为 ""；提供时必须是字符串，且满足
// fs.v1 的相对路径输入规则（UTF-8、无 NUL、不以 / 开头）。规范化与符号链接
// 校验在 path.go 中完成。
func cwdParam(params map[string]any) (string, *pluginkit.Error) {
	raw, ok := params["cwd"]
	if !ok {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", errInvalidCwd()
	}
	if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 || strings.HasPrefix(s, "/") {
		return "", errInvalidCwd()
	}
	return s, nil
}
