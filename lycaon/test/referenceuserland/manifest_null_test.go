package referenceuserland

import (
	"maps"
	"testing"
)

func TestParseManifestRejectsNullUserlandEntry(t *testing.T) {
	valid, err := LoadManifest()
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	for _, id := range IDs {
		t.Run(string(id), func(t *testing.T) {
			input := Manifest{Userlands: maps.Clone(valid.Userlands)}
			input.Userlands[id] = nil
			mutated, err := input.Encode()
			if err != nil {
				t.Fatalf("marshal manifest: %v", err)
			}
			if got, err := ParseManifest(mutated); err == nil || got != nil {
				t.Fatalf("null userland %s returned manifest %v and error %v", id, got, err)
			}
		})
	}
}
