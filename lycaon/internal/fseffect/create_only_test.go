package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A create-only publication takes a free name and never one that something took
// after the caller's last check.
func TestCreateOnlyPublishesAtAFreeNameOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		take func(path string) error
		want string
	}{
		"free":          {want: "new"},
		"file":          {take: func(path string) error { return os.WriteFile(path, []byte("other"), 0o600) }, want: "other"},
		"dangling link": {take: func(path string) error { return os.Symlink("missing", path) }},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "document.txt")
			result, err := replace(ReplaceRequest{
				Location: PathLocation(target), Source: strings.NewReader("new"), Mode: 0o644, CreateOnly: true,
			}, func(at stage) error {
				if at == stageValidated && tc.take != nil {
					return tc.take(target)
				}
				return nil
			})
			if errors.Is(err, os.ErrExist) != (tc.take != nil) || result.Publication.Committed() != (tc.take == nil) {
				t.Fatalf("publication = %v, %v", result.Publication, err)
			}
			if tc.want != "" {
				body, readErr := os.ReadFile(target)
				if readErr != nil || string(body) != tc.want {
					t.Fatalf("document = %q, %v, want %q", body, readErr, tc.want)
				}
			} else if link, readErr := os.Readlink(target); readErr != nil || link != "missing" {
				t.Fatalf("link = %q, %v", link, readErr)
			}
			assertNoStagedSiblings(t, dir)
		})
	}
}

// A staged file another program changed never gets the name, reviewed or not.
func TestChangedStagedFileIsNotPublished(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "document.txt")
	result, err := replace(ReplaceRequest{Location: PathLocation(target), Source: strings.NewReader("mine"), Mode: 0o644}, func(at stage) error {
		if at != stageValidated {
			return nil
		}
		staged, err := filepath.Glob(filepath.Join(dir, ".document.txt.*.tmp"))
		if err != nil || len(staged) != 1 {
			t.Fatalf("staged files = %v, %v", staged, err)
		}
		return os.WriteFile(staged[0], []byte("your"), 0o600)
	})
	if !errors.Is(err, ErrPostcondition) || result.Publication != PublicationNotCommitted {
		t.Fatalf("publication = %v, %v", result.Publication, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("folder holds %v, %v", entries, err)
	}
}
