package projectroot

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SessionAreas holds the canonical absolute scratch and output directories for
// one session. All methods are pure lexical operations and do no filesystem work.
type SessionAreas struct {
	Scratch string
	Output  string
}

// MemoizeSessionAreas caches per-session area lookups for one operation.
// Blank session IDs and a nil lookup return zero SessionAreas.
func MemoizeSessionAreas(lookup func(string) SessionAreas) func(string) SessionAreas {
	if lookup == nil {
		return func(string) SessionAreas { return SessionAreas{} }
	}
	cache := map[string]SessionAreas{}
	return func(id string) SessionAreas {
		id = strings.TrimSpace(id)
		if id == "" {
			return SessionAreas{}
		}
		if cached, ok := cache[id]; ok {
			return cached
		}
		areas := lookup(id)
		cache[id] = areas
		return areas
	}
}

// Dir returns the configured directory for area (scratch or output).
func (a SessionAreas) Dir(area string) string {
	switch strings.ToLower(strings.TrimSpace(area)) {
	case VirtualScratchLabel:
		return strings.TrimSpace(a.Scratch)
	case VirtualOutputLabel:
		return strings.TrimSpace(a.Output)
	default:
		return ""
	}
}

// ToOutsideRel maps a session-area address (@scratch, $scratch, ${scratch},
// @output, $output, ${output}, with or without a relative suffix) to its
// outside-namespace relative path. It returns ("", false) when the address is
// unrecognized, the area directory is unset, or the relative path escapes.
func (a SessionAreas) ToOutsideRel(raw string) (string, bool) {
	area, rel, ok := SessionAddress(raw)
	if !ok {
		return "", false
	}
	dir := a.Dir(area)
	if dir == "" {
		return "", false
	}
	abs, err := SessionPath(dir, rel)
	if err != nil {
		return "", false
	}
	return OutsideRel(abs)
}

// DisplayAbs renders a canonical absolute path under the session's scratch or
// output folder as <prefix>scratch[/rel] or <prefix>output[/rel].
func (a SessionAreas) DisplayAbs(abs, prefix string) (string, bool) {
	if abs == "" || !filepath.IsAbs(abs) {
		return "", false
	}
	cleanAbs := filepath.Clean(abs)
	for _, entry := range []struct{ label, dir string }{
		{VirtualOutputLabel, strings.TrimSpace(a.Output)},
		{VirtualScratchLabel, strings.TrimSpace(a.Scratch)},
	} {
		if entry.dir == "" || !filepath.IsAbs(entry.dir) {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(entry.dir), cleanAbs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if rel == "." {
			return prefix + entry.label, true
		}
		return prefix + entry.label + "/" + filepath.ToSlash(rel), true
	}
	return "", false
}

// ScratchAddress spells a file under session scratch the one way every tool that
// takes a path accepts, command source included. An empty rel names the folder.
func ScratchAddress(rel string) string {
	if rel == "" {
		return "$" + VirtualScratchLabel
	}
	return "$" + VirtualScratchLabel + "/" + rel
}

// AddressedRel returns the part of a displayed path below its folder, for rules
// that judge a file by its own name. ok is false when path names only a folder.
func AddressedRel(path string) (rel string, ok bool) {
	if !strings.HasPrefix(path, "@") {
		if _, _, session := SessionAddress(path); !session {
			return path, true
		}
	}
	_, rel, ok = strings.Cut(path, "/")
	return rel, ok
}

// SessionAddress recognizes an exact host-owned session namespace in either
// @area[/rel], $area[/rel], or ${area}[/rel] spelling. Arbitrary environment
// variables are never matched. The returned relative name retains operand bytes
// and has not been scope-checked.
func SessionAddress(raw string) (area, rel string, ok bool) {
	if rest, found := strings.CutPrefix(raw, "@"); found {
		label, rel, _ := strings.Cut(rest, "/")
		if !IsVirtualRootLabel(label) || strings.TrimSpace(label) != label {
			return "", "", false
		}
		return strings.ToLower(label), rel, true
	}
	if name, rel, found := ParseVariablePrefix(raw); found && IsVirtualRootLabel(name) {
		return strings.ToLower(name), rel, true
	}
	return "", "", false
}

// SessionPath joins a relative operand under a session directory. It refuses a
// path that is absolute or climbs out of the folder. The check is lexical;
// a caller that opens the path also checks its canonical form.
func SessionPath(dirPath, rel string) (string, error) {
	dir := filepath.Clean(strings.TrimSpace(dirPath))
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("session folder %q is not absolute", dirPath)
	}
	if strings.ContainsRune(rel, 0) {
		return "", fmt.Errorf("path contains NUL byte")
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." {
		return dir, nil
	}
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: %s", ErrPathEscape, rel)
	}
	return filepath.Join(dir, clean), nil
}
