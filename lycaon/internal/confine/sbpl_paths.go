package confine

import "strconv"

// sbplProfile holds a rendered macOS Seatbelt profile and its out-of-band path
// parameters. Passing path values through sandbox_init_with_parameters keeps
// every valid filesystem byte out of SBPL's string parser and ${...} expander.
type sbplProfile struct {
	Source string   `json:"source"`
	Params []string `json:"params,omitempty"`
}

type sbplPathKind string

const (
	sbplLiteral sbplPathKind = "literal"
	sbplSubpath sbplPathKind = "subpath"
)

// sbplPathRuleWriter is the single encoder that turns filesystem paths into
// SBPL path filters backed by out-of-band sandbox_init_with_parameters entries.
type sbplPathRuleWriter struct {
	keys   map[string]string
	params []string
}

func (w *sbplPathRuleWriter) pathRule(kind sbplPathKind, path string) string {
	if !sbplPathNeedsParam(path) {
		return "(" + string(kind) + " " + sbplString(path) + ")"
	}
	if w.keys == nil {
		w.keys = map[string]string{}
	}
	key, ok := w.keys[path]
	if !ok {
		key = "P" + strconv.Itoa(len(w.params)/2)
		w.keys[path] = key
		w.params = append(w.params, key, path)
	}
	return "(" + string(kind) + " (param " + sbplString(key) + "))"
}

// sbplPathNeedsParam reports whether path contains any byte that SBPL's string
// reader or ${...} expander could alter, or non-ASCII bytes that JSON encoding
// of the profile source would rewrite. Ordinary paths stay inline to avoid
// libsandbox's quadratic parameter lookup on large profiles.
func sbplPathNeedsParam(path string) bool {
	for i := 0; i < len(path); i++ {
		b := path[i]
		if b < 0x20 || b >= 0x7f || b == '$' || b == '"' || b == '\\' {
			return true
		}
	}
	return false
}
