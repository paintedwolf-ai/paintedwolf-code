package projectroot

import (
	"fmt"
	"path/filepath"
	"strings"
)

// ParseVariablePrefix splits a leading $name, $name/sub, ${name}, or
// ${name}/sub path prefix. ok is true whenever raw begins with a valid shell
// variable reference followed by end-of-string or '/'.
func ParseVariablePrefix(raw string) (name, rest string, ok bool) {
	if !strings.HasPrefix(raw, "$") || len(raw) < 2 {
		return "", "", false
	}
	if raw[1] == '{' {
		closeIdx := strings.IndexByte(raw[2:], '}')
		if closeIdx <= 0 {
			return "", "", false
		}
		candidate := raw[2 : 2+closeIdx]
		if !isShellVarName(candidate) {
			return "", "", false
		}
		after := raw[2+closeIdx+1:]
		if after == "" {
			return candidate, "", true
		}
		if after[0] == '/' {
			return candidate, strings.TrimPrefix(after, "/"), true
		}
		return "", "", false
	}
	slash := strings.IndexByte(raw[1:], '/')
	var candidate, after string
	if slash < 0 {
		candidate = raw[1:]
	} else {
		candidate = raw[1 : 1+slash]
		after = strings.TrimPrefix(raw[1+slash:], "/")
	}
	if !isShellVarName(candidate) {
		return "", "", false
	}
	return candidate, after, true
}

// StartsWithExpansion reports whether a shell would replace the start of raw,
// as in $name, $1, ${name:-x} or $(command).
func StartsWithExpansion(raw string) bool {
	rest, dollar := strings.CutPrefix(raw, "$")
	return dollar && rest != "" && (strings.ContainsRune("{(@*#?-$!0123456789", rune(rest[0])) || isShellVarName(rest[:1]))
}

func isShellVarName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

// IsFolderAddress reports whether raw is written as @label/path or $name/path.
func IsFolderAddress(raw string) bool {
	_, _, variable := ParseVariablePrefix(raw)
	return variable || strings.HasPrefix(raw, "@")
}

// ExpandVariableAddress translates a leading $name or $name/sub (or ${name})
// into the corresponding @label or @scratch/@output address so existing
// root, branch, scratch, and approval resolution apply identically.
// If raw does not start with a variable prefix, matched is false and raw is
// returned unchanged. An unknown variable returns ErrUnknownRootLabel.
func ExpandVariableAddress(roots []RootRef, raw string) (expanded string, matched bool, err error) {
	name, rest, ok := ParseVariablePrefix(raw)
	if !ok {
		return raw, false, nil
	}
	if name == VirtualScratchLabel || name == VirtualOutputLabel {
		if rest == "" {
			return "@" + name, true, nil
		}
		return "@" + name + "/" + rest, true, nil
	}
	for _, r := range roots {
		if r.Outside || r.Variable == "" {
			continue
		}
		if r.Variable == name {
			if r.Label != "" {
				if rest == "" {
					return "@" + r.Label, true, nil
				}
				return "@" + r.Label + "/" + rest, true, nil
			}
			if rest == "" {
				return r.Path, true, nil
			}
			return filepath.Join(r.Path, filepath.FromSlash(rest)), true, nil
		}
	}
	return "", true, fmt.Errorf("%w: $%s", ErrUnknownRootLabel, name)
}
