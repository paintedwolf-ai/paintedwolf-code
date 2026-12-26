package confine

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// sbplProfile holds a rendered macOS Seatbelt profile and its out-of-band path
// parameters. Passing path values through sandbox_init_with_parameters keeps
// every valid filesystem byte out of SBPL's string parser and ${...} expander.
type sbplProfile struct {
	Source string   `json:"source"`
	Params []string `json:"params,omitempty"`
}

func (p sbplProfile) encode() (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("encode seatbelt profile: %w", err)
	}
	return string(raw), nil
}

func decodeSBPLProfile(raw []byte) (sbplProfile, error) {
	var p sbplProfile
	if err := json.Unmarshal(raw, &p); err != nil {
		return sbplProfile{}, fmt.Errorf("decode seatbelt profile: %w", err)
	}
	if p.Source == "" {
		return sbplProfile{}, fmt.Errorf("empty seatbelt profile source")
	}
	if len(p.Params)%2 != 0 {
		return sbplProfile{}, fmt.Errorf("odd seatbelt parameter count %d", len(p.Params))
	}
	return p, nil
}

// expandForInspection substitutes parameter references with quoted literals for
// structural profile assertions in tests.
func (p sbplProfile) expandForInspection() string {
	if len(p.Params) == 0 {
		return p.Source
	}
	pairs := make([]string, 0, len(p.Params))
	for i := 0; i+1 < len(p.Params); i += 2 {
		pairs = append(pairs, `(param "`+p.Params[i]+`")`, sbplString(p.Params[i+1]))
	}
	return strings.NewReplacer(pairs...).Replace(p.Source)
}

// sbplPathRuleWriter is the single encoder that turns filesystem paths into
// SBPL path filters backed by out-of-band sandbox_init_with_parameters entries.
type sbplPathRuleWriter struct {
	keys   map[string]string
	params []string
}

func (w *sbplPathRuleWriter) param(path string) string {
	if w.keys == nil {
		w.keys = map[string]string{}
	}
	if key, ok := w.keys[path]; ok {
		return `(param "` + key + `")`
	}
	key := "P" + strconv.Itoa(len(w.params)/2)
	w.keys[path] = key
	w.params = append(w.params, key, path)
	return `(param "` + key + `")`
}

func (w *sbplPathRuleWriter) literal(path string) string {
	return "(literal " + w.param(path) + ")"
}

func (w *sbplPathRuleWriter) subpath(path string) string {
	return "(subpath " + w.param(path) + ")"
}
