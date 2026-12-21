package oarcopytest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/hostsyntax"
)

// ExecutableFacts returns every executable host fact and its grammar from
// internal/oarcopy/executable_facts.json.
func ExecutableFacts() map[string]hostsyntax.Grammar {
	path := filepath.Join(configlayout.FindModuleRoot(), "internal", "oarcopy", "executable_facts.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		panic(fmt.Sprintf("oarcopytest: read %s: %v", path, err))
	}
	var out map[string]hostsyntax.Grammar
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(fmt.Sprintf("oarcopytest: decode %s: %v", path, err))
	}
	return out
}
