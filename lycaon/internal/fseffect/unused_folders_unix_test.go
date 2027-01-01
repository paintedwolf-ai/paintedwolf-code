//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Folders made for an entry go away with it when it is not published, and only
// those: what was there before or came to hold something else stays.
func TestAnUnpublishedEntryLeavesNoFolder(t *testing.T) {
	refused := errors.New("refused")
	refuse := func(Target, Result) error { return refused }
	for name, write := range map[string]func(Location) error{
		"review": func(loc Location) error {
			_, err := Replace(ReplaceRequest{Location: loc, Source: strings.NewReader("text"), ReviewStaged: refuse})
			return err
		},
		"commit": func(loc Location) error {
			_, err := Replace(ReplaceRequest{Location: loc, Source: strings.NewReader("text"), BeforeCommit: refuse})
			return err
		},
		"abandoned": func(loc Location) error {
			staged, _, err := StageReplace(ReplaceRequest{Location: loc, Source: strings.NewReader("text")})
			staged.Close()
			return errors.Join(err, refused)
		},
		"move": func(loc Location) error {
			return relocateEntry(Location{Root: loc.Root, Rel: "absent"}, loc, false, true, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "make a folder", os.Mkdir(filepath.Join(root, "before"), 0o755))
			if err := write(Location{Root: root, Rel: filepath.FromSlash("before/new/deeper/file.txt")}); err == nil {
				t.Fatal("the write was published")
			}
			entries, err := os.ReadDir(filepath.Join(root, "before"))
			testutil.FailErr(t, "list the earlier folder", err)
			if len(entries) != 0 {
				t.Fatalf("left behind: %v", entries)
			}
		})
	}

	root := t.TempDir()
	_, err := Replace(ReplaceRequest{Location: Location{Root: root, Rel: filepath.FromSlash("new/deeper/file.txt")}, Source: strings.NewReader("text"),
		ReviewStaged: func(Target, Result) error {
			testutil.FailErr(t, "write another file", os.WriteFile(filepath.Join(root, "new", "other.txt"), []byte("kept"), 0o600))
			return refused
		}})
	if !errors.Is(err, refused) {
		t.Fatalf("write = %v, want the refusal", err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "new"))
	testutil.FailErr(t, "list the shared folder", err)
	if len(entries) != 1 || entries[0].Name() != "other.txt" {
		t.Fatalf("shared folder holds %v, want the other file alone", entries)
	}
}
