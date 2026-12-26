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
	prefix string
	keys   map[string]string
	params []string
}

func (w *sbplPathRuleWriter) pathRule(kind sbplPathKind, path string) string {
	if w.keys == nil {
		w.keys = map[string]string{}
	}
	key, ok := w.keys[path]
	if !ok {
		prefix := w.prefix
		if prefix == "" {
			prefix = "P"
		}
		key = prefix + strconv.Itoa(len(w.params)/2)
		w.keys[path] = key
		w.params = append(w.params, key, path)
	}
	return "(" + string(kind) + " (param " + sbplString(key) + "))"
}
