package hostterm

import (
	"encoding/json"
	"math"
	"strconv"

	"platform/pkg/pluginkit"
)

const (
	minDimension = 1
	maxDimension = 1000
	defaultCols  = 80
	defaultRows  = 24
)

// parseDimension parses an optional positive cols/rows integer. Missing values
// return fallback and present=false. Invalid values are hostterm.invalid_size.
func parseDimension(params map[string]any, key string, fallback int) (int, bool, *pluginkit.Error) {
	raw, ok := params[key]
	if !ok {
		return fallback, false, nil
	}
	n, ok := toInt(raw)
	if !ok || n < minDimension || n > maxDimension {
		return 0, true, errInvalidSize("hostterm: " + key + " must be an integer between 1 and 1000")
	}
	return n, true, nil
}

func parseRequiredDimension(params map[string]any, key string) (int, *pluginkit.Error) {
	raw, ok := params[key]
	if !ok {
		return 0, errInvalidSize("hostterm: " + key + " is required and must be an integer between 1 and 1000")
	}
	n, ok := toInt(raw)
	if !ok || n < minDimension || n > maxDimension {
		return 0, errInvalidSize("hostterm: " + key + " must be an integer between 1 and 1000")
	}
	return n, nil
}

func stringParam(params map[string]any, key string) (string, bool) {
	raw, ok := params[key]
	if !ok {
		return "", false
	}
	s, ok := raw.(string)
	if !ok || s == "" {
		return "", false
	}
	return s, true
}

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

func maxInt() int { return int(^uint(0) >> 1) }

func floatToInt(f float64) (int, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, false
	}
	if f < -1e9 || f > 1e9 {
		return 0, false
	}
	return int(f), true
}
