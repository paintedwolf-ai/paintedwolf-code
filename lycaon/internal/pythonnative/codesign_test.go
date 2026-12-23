package pythonnative

import (
	"path/filepath"
	"testing"
)

func TestRunCodesignFailsClosedOnMissingTarget(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nonexistent.dylib")
	if _, err := RunCodesign(t.Context(), "--verify", "--strict", missing); err == nil {
		t.Fatal("expected RunCodesign to fail closed for missing target or non-darwin host")
	}
}
