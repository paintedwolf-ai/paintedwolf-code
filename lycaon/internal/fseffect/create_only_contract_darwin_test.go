package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// ExerciseCreateOnlyVolume injects competing writes at the copy boundary.
// The external test supplies the mount because the process launcher uses fseffect.
func ExerciseCreateOnlyVolume(t *testing.T, volume string) {
	t.Helper()
	save := func(name, content string, at func(string) error) (Result, error) {
		target := filepath.Join(volume, name)
		return replace(ReplaceRequest{
			Location: PathLocation(target), Source: strings.NewReader(content), Mode: 0o644, CreateOnly: true,
		}, func(now stage) error {
			if now == stageCopied && at != nil {
				return at(target)
			}
			return nil
		})
	}
	holds := func(name, want string) {
		t.Helper()
		if body, err := os.ReadFile(filepath.Join(volume, name)); err != nil || string(body) != want {
			t.Fatalf("%s = %q, %v, want %q", name, body, err, want)
		}
	}
	result, err := save("document.txt", "first", nil)
	if err != nil || !result.Publication.Committed() || !result.Verified {
		t.Fatalf("new file = %v, %v", result.Publication, err)
	}
	result, err = save("document.txt", "second", nil)
	if !errors.Is(err, os.ErrExist) || result.Publication.Committed() {
		t.Fatalf("taken name = %v, %v", result.Publication, err)
	}
	holds("document.txt", "first")
	result, err = save("contested.txt", "ours", func(target string) error {
		other := filepath.Join(volume, "other")
		testutil.FailErr(t, "write the other file", os.WriteFile(other, []byte("theirs"), 0o600))
		return os.Rename(other, target)
	})
	if !errors.Is(err, os.ErrExist) || result.Publication.Committed() {
		t.Fatalf("contested name = %v, %v", result.Publication, err)
	}
	holds("contested.txt", "theirs")
	result, err = save("shared.txt", "mine", func(target string) error {
		testutil.FailErr(t, "write into the new file", os.WriteFile(target, []byte("your"), 0o600))
		return errors.New("sync failed")
	})
	if err == nil || result.Publication != PublicationReplaced {
		t.Fatalf("shared file = %v, %v", result.Publication, err)
	}
	holds("shared.txt", "your")
	assertNoStagedSiblings(t, volume)
}
