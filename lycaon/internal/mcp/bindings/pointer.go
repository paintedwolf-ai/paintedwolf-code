package bindings

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// getPointer resolves an RFC 6901 JSON Pointer against a decoded JSON value.
// pointer must be non-empty and start with '/'.
func getPointer(doc any, pointer string) (any, error) {
	if pointer == "" {
		return nil, fmt.Errorf("empty JSON Pointer")
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, fmt.Errorf("JSON Pointer must start with /: %q", pointer)
	}
	cur := doc
	for _, raw := range strings.Split(pointer[1:], "/") {
		part := unescapePointerToken(raw)
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[part]
			if !ok {
				return nil, fmt.Errorf("pointer %q: missing key %q", pointer, part)
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("pointer %q: array index %q: %w", pointer, part, err)
			}
			if idx < 0 || idx >= len(node) {
				return nil, fmt.Errorf("pointer %q: index %d out of range", pointer, idx)
			}
			cur = node[idx]
		default:
			return nil, fmt.Errorf("pointer %q: cannot traverse %T", pointer, cur)
		}
	}
	return cur, nil
}

func unescapePointerToken(s string) string {
	s = strings.ReplaceAll(s, "~1", "/")
	s = strings.ReplaceAll(s, "~0", "~")
	return s
}

func coerceField(spec FieldSpec, raw any) (any, error) {
	if spec.Equals != "" {
		if spec.Type != TypeBool {
			return nil, fmt.Errorf("equals only allowed on bool fields")
		}
		s, ok := rawAsString(raw)
		if !ok {
			return false, nil
		}
		return s == spec.Equals, nil
	}
	switch spec.Type {
	case TypeBool:
		b, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("want bool, got %T", raw)
		}
		return b, nil
	case TypeString:
		s, ok := rawAsString(raw)
		if !ok {
			return nil, fmt.Errorf("want string, got %T", raw)
		}
		return s, nil
	case TypeInt:
		n, ok := rawAsInt(raw)
		if !ok {
			return nil, fmt.Errorf("want int, got %T", raw)
		}
		return n, nil
	default:
		return nil, fmt.Errorf("unknown type %q", spec.Type)
	}
}

func rawAsString(raw any) (string, bool) {
	s, ok := raw.(string)
	return s, ok
}

func rawAsInt(raw any) (int64, bool) {
	switch v := raw.(type) {
	case float64:
		if v != float64(int64(v)) {
			return 0, false
		}
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	case json.Number:
		return parseJSONWholeInt64(v.String())
	default:
		return 0, false
	}
}

func parseJSONWholeInt64(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	neg := false
	s := raw
	if s[0] == '-' {
		neg = true
		s = s[1:]
		if s == "" {
			return 0, false
		}
	}
	mantissa := s
	var exp int64
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		mantissa = s[:idx]
		expStr := s[idx+1:]
		parsedExp, err := strconv.ParseInt(expStr, 10, 64)
		if err != nil {
			if allJSONZeros(mantissa) {
				return 0, true
			}
			return 0, false
		}
		exp = parsedExp
	}
	intPart, fracPart, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(intPart+fracPart, "0")
	if digits == "" {
		return 0, true
	}
	scale := exp - int64(len(fracPart))
	for len(digits) > 0 && digits[len(digits)-1] == '0' {
		digits = digits[:len(digits)-1]
		scale++
	}
	if scale < 0 || scale > 19 || int64(len(digits))+scale > 19 {
		return 0, false
	}
	whole := digits + strings.Repeat("0", int(scale))
	if neg {
		whole = "-" + whole
	}
	n, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func allJSONZeros(mantissa string) bool {
	hasDigit := false
	for i := 0; i < len(mantissa); i++ {
		c := mantissa[i]
		if c == '.' {
			continue
		}
		if c != '0' {
			return false
		}
		hasDigit = true
	}
	return hasDigit
}
