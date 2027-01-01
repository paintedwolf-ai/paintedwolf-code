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
		"hard link": func(loc Location) error {
			if err := os.WriteFile(filepath.Join(loc.Root, "source.txt"), []byte("text"), 0o600); err != nil {
				return err
			}
			return HardLink(HardLinkRequest{Source: Location{Root: loc.Root, Rel: "source.txt"}, Location: loc, DirMode: 0o755,
				BeforeCommit: func(Target) error { return refused }})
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
}

func makeFolder(t *testing.T, folder string) {
	t.Helper()
	testutil.FailErr(t, "make the folder", os.MkdirAll(folder, 0o755))
}

// While text waits for its review, the project looks as it did before. What
// another command makes there meanwhile is that command's: it outlives a
// refusal, and a file is never replaced by text that was reviewed without it.
func TestTextUnderReviewChangesNoFolder(t *testing.T) {
	refused := errors.New("refused")
	for _, c := range []struct {
		name    string
		answer  error
		during  func(*testing.T, string) // while the question waits
		late    func(*testing.T, string) // after the last check
		want    error
		content string
	}{
		{"refused alone", refused, nil, nil, refused, ""},
		{"approved alone", nil, nil, nil, nil, "reviewed"},
		{"refused, folder made meanwhile", refused, makeFolder, nil, refused, ""},
		{"approved, folder made meanwhile", nil, makeFolder, nil, nil, "reviewed"},
		{"approved, file made after the last check", nil, nil, func(t *testing.T, folder string) {
			makeFolder(t, folder)
			testutil.FailErr(t, "write another file", os.WriteFile(filepath.Join(folder, "file.txt"), []byte("other"), 0o600))
		}, ErrPredicateChanged, "other"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			folder := filepath.Join(root, "new", "deeper")
			_, err := Replace(ReplaceRequest{
				Location: Location{Root: root, Rel: filepath.FromSlash("new/deeper/file.txt")}, Source: strings.NewReader("reviewed"), Mode: 0o600,
				ReviewStaged: func(target Target, _ Result) error {
					if _, err := target.Open(); !os.IsNotExist(err) {
						t.Errorf("the reviewed target: %v, want it absent", err)
					}
					if _, err := os.Lstat(filepath.Join(root, "new")); !os.IsNotExist(err) {
						t.Errorf("a folder exists during the review: %v", err)
					}
					if c.during != nil {
						c.during(t, folder)
					}
					return c.answer
				},
				BeforeCommit: func(Target, Result) error {
					if c.late != nil {
						c.late(t, folder)
					}
					return nil
				},
			})
			if !errors.Is(err, c.want) {
				t.Fatalf("write = %v, want %v", err, c.want)
			}
			if _, err := os.Stat(folder); c.during != nil && err != nil {
				t.Fatalf("the other command's folder is gone: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(folder, "file.txt"))
			if string(got) != c.content || (c.content == "") != os.IsNotExist(err) {
				t.Fatalf("file holds %q (%v), want %q", got, err, c.content)
			}
		})
	}
}
