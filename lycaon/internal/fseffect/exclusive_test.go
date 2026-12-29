package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateExclusiveAndRenameNoReplacePreserveExistingFiles(t *testing.T) {
	root := t.TempDir()

	// CreateExclusive succeeds when destination is absent.
	if _, err := CreateExclusive(ReplaceRequest{
		Location: Location{Root: root, Rel: "first.txt"},
		Source:   strings.NewReader("original"),
		Mode:     0o600,
	}); err != nil {
		t.Fatalf("CreateExclusive absent: %v", err)
	}

	// CreateExclusive fails with os.ErrExist when destination exists, leaving original intact.
	if _, err := CreateExclusive(ReplaceRequest{
		Location: Location{Root: root, Rel: "first.txt"},
		Source:   strings.NewReader("overwrite-attempt"),
		Mode:     0o600,
	}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("CreateExclusive existing err = %v, want os.ErrExist", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "first.txt"))
	if err != nil || string(got) != "original" {
		t.Fatalf("first.txt = (%q, %v), want original", got, err)
	}

	// RenameNoReplace refuses to overwrite an existing destination.
	if _, err := CreateExclusive(ReplaceRequest{
		Location: Location{Root: root, Rel: "second.txt"},
		Source:   strings.NewReader("second"),
		Mode:     0o600,
	}); err != nil {
		t.Fatalf("CreateExclusive second: %v", err)
	}
	if err := RenameNoReplace(root, "second.txt", "first.txt"); !errors.Is(err, os.ErrExist) {
		t.Fatalf("RenameNoReplace existing err = %v, want os.ErrExist", err)
	}
	gotFirst, _ := os.ReadFile(filepath.Join(root, "first.txt"))
	gotSecond, _ := os.ReadFile(filepath.Join(root, "second.txt"))
	if string(gotFirst) != "original" || string(gotSecond) != "second" {
		t.Fatalf("RenameNoReplace corrupted files: first=%q second=%q", gotFirst, gotSecond)
	}

	// RenameNoReplace succeeds when destination is absent.
	if err := RenameNoReplace(root, "second.txt", "third.txt"); err != nil {
		t.Fatalf("RenameNoReplace free dest: %v", err)
	}
	gotThird, err := os.ReadFile(filepath.Join(root, "third.txt"))
	if err != nil || string(gotThird) != "second" {
		t.Fatalf("third.txt = (%q, %v), want second", gotThird, err)
	}
}
