package wirespec

import "regexp"

// TSEnumUnions returns the string unions generated into types.ts, by name.
func TSEnumUnions[T any](content string, item func(string, int) T) map[string][]T {
	out := make(map[string][]T)
	// Generated nested enums only. `*` admits single-value enums, which
	// openapi-typescript emits as one bare string literal.
	nested := regexp.MustCompile(`(?m)^        (\w+):\s("(?:[^"]+)"(?:\s*\|\s*"(?:[^"]+)")*);`)
	literal := regexp.MustCompile(`"([^"]+)"`)
	for _, m := range nested.FindAllStringSubmatchIndex(content, -1) {
		name := content[m[2]:m[3]]
		for _, v := range literal.FindAllStringSubmatchIndex(content[m[4]:m[5]], -1) {
			start := m[4] + v[2]
			out[name] = append(out[name], item(content[start:m[4]+v[3]], start))
		}
	}
	return out
}
