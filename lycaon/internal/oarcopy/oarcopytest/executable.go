package oarcopytest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/lycaon/lycaon/internal/hostsyntax"
)

// ExecutableFacts returns every executable host fact and its grammar from
// internal/oarcopy/executable_facts.json.
func ExecutableFacts() map[string]hostsyntax.Grammar {
	path := executableFactsPath()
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

func executableFactsPath() string {
	if _, file, _, ok := runtime.Caller(0); ok && filepath.IsAbs(file) {
		return filepath.Join(filepath.Dir(file), "..", "executable_facts.json")
	}
	dir, err := os.Getwd()
	if err != nil {
		panic(fmt.Sprintf("oarcopytest: resolve working directory: %v", err))
	}
	for {
		for _, candidate := range []string{
			filepath.Join(dir, "internal", "oarcopy", "executable_facts.json"),
			filepath.Join(dir, "lycaon", "internal", "oarcopy", "executable_facts.json"),
		} {
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
				return candidate
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			panic("oarcopytest: locate internal/oarcopy/executable_facts.json")
		}
		dir = parent
	}
}
