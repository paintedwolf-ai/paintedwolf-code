package extpacks

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLoadSuggestionFileBoundary(t *testing.T) {
	dir := t.TempDir()

	// Positive: missing file returns empty advisory manifest without error.
	empty, err := LoadSuggestionFile(filepath.Join(dir, "absent.yaml"))
	testutil.FailErr(t, "LoadSuggestionFile absent", err)
	if len(empty.Suggest) != 0 {
		t.Fatalf("absent manifest suggest = %v, want empty", empty.Suggest)
	}

	// Negative: malformed YAML returns SuggestionInvalidError.
	badPath := filepath.Join(dir, "bad.yaml")
	testutil.FailErr(t, "write malformed suggestion", os.WriteFile(badPath, []byte(":::not-yaml\n\t["), 0o644))
	if _, err := LoadSuggestionFile(badPath); err == nil {
		t.Fatal("LoadSuggestionFile accepted malformed YAML")
	} else {
		var inv *SuggestionInvalidError
		if !errors.As(err, &inv) {
			t.Fatalf("malformed YAML err = %T (%v), want *SuggestionInvalidError", err, err)
		}
	}

	// Negative: directory path returns read error.
	if _, err := LoadSuggestionFile(dir); err == nil {
		t.Fatal("LoadSuggestionFile accepted directory path")
	}

	// Positive: valid suggestion manifest parses cleanly.
	goodPath := filepath.Join(dir, "good.yaml")
	testutil.FailErr(t, "write valid suggestion", os.WriteFile(goodPath, []byte("format: 1\nsuggest:\n  - id: example-pack\n    source: https://example.com/pack.git\n"), 0o644))
	manifest, err := LoadSuggestionFile(goodPath)
	testutil.FailErr(t, "LoadSuggestionFile valid", err)
	if len(manifest.Suggest) != 1 || manifest.Suggest[0].ID != "example-pack" {
		t.Fatalf("unexpected valid manifest: %+v", manifest)
	}
}
