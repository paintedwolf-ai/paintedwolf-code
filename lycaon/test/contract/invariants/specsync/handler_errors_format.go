package specsync

import (
	"go/ast"
	"go/constant"
	"go/types"
)

// fmtErrorfWrapArgs returns only the call arguments bound to %w verbs in a
// fmt.Errorf call. Diagnostic verbs like %v or %s do not wrap errors for
// errors.Is. If the format string is non-constant, all error-typed arguments
// are conservatively returned.
func fmtErrorfWrapArgs(call *ast.CallExpr, info *types.Info) []ast.Expr {
	if len(call.Args) < 2 {
		return nil
	}
	if tv, ok := info.Types[call.Args[0]]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		indices := fmtErrorfWrapArgIndices(constant.StringVal(tv.Value))
		var out []ast.Expr
		for _, idx := range indices {
			if 1+idx < len(call.Args) {
				out = append(out, call.Args[1+idx])
			}
		}
		return out
	}
	var out []ast.Expr
	for _, arg := range call.Args[1:] {
		if t := info.TypeOf(arg); t != nil && types.Implements(t, errorInterfaceType) {
			out = append(out, arg)
		}
	}
	return out
}

// fmtErrorfWrapArgIndices parses a Go fmt format string and returns the 0-based
// variadic argument indices corresponding to %w verbs.
func fmtErrorfWrapArgIndices(format string) []int {
	var indices []int
	argNum := 0
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		i++
		if i >= len(format) {
			break
		}
		if format[i] == '%' {
			continue
		}
		// Parse flags.
		for i < len(format) && (format[i] == '+' || format[i] == '-' || format[i] == '#' || format[i] == ' ' || format[i] == '0') {
			i++
		}
		explicitIdx := -1
		// Optional explicit index before width or verb.
		if idx, next, ok := parseFormatArgIndex(format, i); ok {
			explicitIdx = idx
			i = next
		}
		// Width: '*' or digits.
		if i < len(format) && format[i] == '*' {
			if explicitIdx >= 0 {
				argNum = explicitIdx + 1
				explicitIdx = -1
			} else {
				argNum++
			}
			i++
		} else {
			for i < len(format) && format[i] >= '0' && format[i] <= '9' {
				i++
			}
		}
		// Precision: '.' followed by optional [n], '*' or digits.
		if i < len(format) && format[i] == '.' {
			i++
			precIdx := -1
			if idx, next, ok := parseFormatArgIndex(format, i); ok {
				precIdx = idx
				i = next
			}
			if i < len(format) && format[i] == '*' {
				if precIdx >= 0 {
					argNum = precIdx + 1
				} else {
					argNum++
				}
				i++
			} else {
				for i < len(format) && format[i] >= '0' && format[i] <= '9' {
					i++
				}
			}
		}
		// Optional explicit index immediately before the verb.
		if idx, next, ok := parseFormatArgIndex(format, i); ok {
			explicitIdx = idx
			i = next
		}
		if i >= len(format) {
			break
		}
		verbArg := argNum
		if explicitIdx >= 0 {
			verbArg = explicitIdx
			argNum = explicitIdx + 1
		} else {
			argNum++
		}
		if format[i] == 'w' {
			indices = append(indices, verbArg)
		}
	}
	return indices
}

func parseFormatArgIndex(format string, i int) (int, int, bool) {
	if i >= len(format) || format[i] != '[' {
		return -1, i, false
	}
	j := i + 1
	val := 0
	digits := 0
	for j < len(format) && format[j] >= '0' && format[j] <= '9' {
		val = val*10 + int(format[j]-'0')
		digits++
		j++
	}
	if digits == 0 || j >= len(format) || format[j] != ']' || val <= 0 {
		return -1, i, false
	}
	return val - 1, j + 1, true
}
