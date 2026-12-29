package wireschema

import (
	"fmt"
	"strings"
)

// EnumFile returns the Go output filename for a declared vocabulary.
func EnumFile(name, override string) string {
	if f := strings.TrimSpace(override); f != "" {
		return f
	}
	return SnakeFile(name) + "_ids.generated.go"
}

// EnumConstant resolves the Go declaration for one vocabulary member. A
// declared prefix, even an empty one, replaces the vocabulary's name.
func EnumConstant(name string, prefix *string, id, suffix string) (string, error) {
	if prefix != nil {
		name = strings.TrimSpace(*prefix)
	}
	if suffix = strings.TrimSpace(suffix); suffix == "" {
		suffix = SnakeToExported(id)
	}
	if suffix == "" {
		return "", fmt.Errorf("cannot derive const name for %s %q", name, id)
	}
	return name + suffix, nil
}

// SnakeFile separates exported identifier capitals with underscores.
func SnakeFile(name string) string {
	var b strings.Builder
	for i, r := range name {
		if i > 0 && r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
		}
		if r >= 'A' && r <= 'Z' {
			b.WriteRune(r - 'A' + 'a')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SnakeToExported derives an exported identifier from a wire ID.
func SnakeToExported(id string) string {
	parts := strings.Split(id, "_")
	var b strings.Builder
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]))
		if len(p) > 1 {
			b.WriteString(p[1:])
		}
	}
	return b.String()
}
