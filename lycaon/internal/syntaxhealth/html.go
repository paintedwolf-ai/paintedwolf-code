package syntaxhealth

import (
	"bytes"
	"github.com/odvcencio/gotreesitter"
)

// The HTML grammar can report a text-node error beginning at a literal '&'
// followed by HTML whitespace. Repair only that token in the parser input so
// independent faults in the same element still pass through the normal gate.
func normalizeHTMLTextFaults(src []byte, faults []fault, language *gotreesitter.Language) []byte {
	var repaired []byte
	for _, f := range faults {
		if f.kind != DiagnosticError || f.start < 0 || f.start+1 >= len(src) || src[f.start] != '&' {
			continue
		}
		parent := f.node.Parent()
		for parent != nil && parent.IsError() {
			parent = parent.Parent()
		}
		if parent == nil {
			continue
		}
		switch parent.Type(language) {
		case "element", "document":
		default:
			continue
		}
		for i := f.start; i < f.end && i+1 < len(src); i++ {
			if src[i] == '<' || src[i] == '>' {
				break
			}
			if src[i] != '&' {
				continue
			}
			switch src[i+1] {
			case ' ', '\t', '\n', '\f', '\r':
			default:
				continue
			}
			if repaired == nil {
				repaired = bytes.Clone(src)
			}
			repaired[i] = 'x'
		}
	}
	return repaired
}
