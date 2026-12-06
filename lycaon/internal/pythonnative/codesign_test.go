package pythonnative

import (
	"path/filepath"
	"testing"
)

func TestSupportsSignedBundleBinding(t *testing.T) {
	if !SupportsSignedBundleBinding("darwin") {
		t.Fatal("expected darwin to support signed bundle binding")
	}
	for _, goos := range []string{"linux", "windows", ""} {
		if SupportsSignedBundleBinding(goos) {
			t.Fatalf("expected %q not to support signed bundle binding", goos)
		}
	}
}

func TestRunCodesignFailsClosedOnMissingTarget(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nonexistent.dylib")
	if _, err := RunCodesign("--verify", "--strict", missing); err == nil {
		t.Fatal("expected RunCodesign to fail closed for missing target or non-darwin host")
	}
}
