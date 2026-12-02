package sandboxmark

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRemoveDeletesOnlyTheMarkAndAnEmptiedParent(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "sandbox-marks")
	first, second := filepath.Join(parent, "1-a"), filepath.Join(parent, "2-b")
	for _, dir := range []string{first, second} {
		testutil.FailErr(t, "create mark", os.MkdirAll(dir, 0o700))
		for _, name := range []string{ownName, foreignName} {
			testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(dir, name), nil, 0o400))
		}
	}
	Remove("relative/mark")
	Remove(first)
	if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the removed mark remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(second, ownName)); err != nil {
		t.Fatalf("removing one mark touched another engine's: %v", err)
	}
	Remove(second)
	if _, err := os.Stat(parent); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the emptied parent remains: %v", err)
	}
}

func TestLiveLaunchMarkRegistryTracksAndRemovesByOwner(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "sandbox-marks")
	dirA := filepath.Join(parent, "a")
	dirB := filepath.Join(parent, "b")
	for _, dir := range []string{dirA, dirB} {
		testutil.FailErr(t, "create mark dir", os.MkdirAll(dir, 0o700))
	}
	markA := Launch{dir: dirA}
	markB := Launch{dir: dirB}
	ownerA := Owner{ProjectID: "proj-1", ChatID: "chat-a"}
	ownerB := Owner{ProjectID: "proj-1", ChatID: "chat-b"}
	RegisterLaunch(ownerA, markA)
	RegisterLaunch(ownerB, markB)
	t.Cleanup(func() {
		markA.Remove()
		markB.Remove()
	})
	if got := LiveMarks(ownerA); !slices.Equal(got, []string{dirA}) {
		t.Fatalf("LiveMarks(ownerA) = %v, want [%s]", got, dirA)
	}
	if got := LiveMarks(ownerB); !slices.Equal(got, []string{dirB}) {
		t.Fatalf("LiveMarks(ownerB) = %v, want [%s]", got, dirB)
	}
	markA.Remove()
	if got := LiveMarks(ownerA); len(got) != 0 {
		t.Fatalf("LiveMarks(ownerA) after Remove = %v, want empty", got)
	}
	if got := LiveMarks(ownerB); !slices.Equal(got, []string{dirB}) {
		t.Fatalf("LiveMarks(ownerB) affected by ownerA Remove: %v", got)
	}
}
