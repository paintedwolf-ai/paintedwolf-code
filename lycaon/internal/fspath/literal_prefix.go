package fspath

import (
	"path/filepath"
	"strings"
)

// LiteralPrefix is the part of a path before its first name with a wildcard,
// or "." when nothing precedes it. An absolute path stays absolute.
func LiteralPrefix(raw string) string {
	slash := filepath.ToSlash(strings.TrimSpace(raw))
	slash = strings.TrimPrefix(slash, "./")
	volume := filepath.VolumeName(raw)
	absolute := filepath.IsAbs(raw)
	slash = strings.TrimPrefix(slash, filepath.ToSlash(volume))
	if slash == "" || slash == "." {
		return "."
	}
	var kept []string
	for _, part := range strings.Split(slash, "/") {
		if part == "" || part == "." {
			continue
		}
		if strings.ContainsAny(part, "*?[") {
			break
		}
		kept = append(kept, part)
	}
	if len(kept) == 0 {
		if absolute {
			return volume + string(filepath.Separator)
		}
		return "."
	}
	prefix := filepath.Join(kept...)
	if absolute {
		return volume + string(filepath.Separator) + prefix
	}
	return prefix
}
