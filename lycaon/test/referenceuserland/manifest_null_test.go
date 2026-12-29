package referenceuserland

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseManifestRejectsNullUserlandEntry(t *testing.T) {
	valid, err := LoadManifest()
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	raw, err := valid.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var doc map[string]map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	first := string(IDs[0])
	doc["userlands"][first] = nil
	mutated, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, err := ParseManifest(mutated); err == nil || !strings.Contains(err.Error(), "null") {
		t.Fatalf("ParseManifest(null entry) error = %v, want null-entry error", err)
	}
}
