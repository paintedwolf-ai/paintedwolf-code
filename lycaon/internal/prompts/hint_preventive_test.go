package prompts

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/hintregistry"
)

// For OAR and copy-only units in every category: a preventive declaration
// loads only on a recoverable rule, and an undeclared one is never preventive.
func TestPreventiveDeclarationLoadsOnlyOnRecoverableRules(t *testing.T) {
	layouts := map[string]string{
		"oar":       "spec_version: \"1.0\"\nx-paintedwolf-category: %s\nx-paintedwolf-preventive: %t\n",
		"copy-only": "category: %s\npreventive: %t\n",
	}
	for layout, body := range layouts {
		for _, category := range []string{"recoverable", "terminal", "advisory", ""} {
			for _, preventive := range []bool{false, true} {
				entry := hintregistry.Entry{Code: "SAMPLE", Body: fmt.Appendf(nil, body, category, preventive)}
				rows, err := LoadHintCodeRowsFromEntries([]hintregistry.Entry{entry})
				refused := preventive && category != "recoverable"
				if refused != (err != nil) {
					t.Fatalf("%s %q preventive=%v: err = %v", layout, category, preventive, err)
				}
				if err == nil && rows["SAMPLE"].Preventive != preventive {
					t.Fatalf("%s %q: preventive = %v, want %v", layout, category, rows["SAMPLE"].Preventive, preventive)
				}
			}
		}
	}
}
