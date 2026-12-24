package projectsource

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

func TestMakeEditableAddsOnlyOwnerWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows exposes the read-only attribute rather than Unix mode bits")
	}
	p, root := writeTestProject(t, map[string]string{"script.sh": "#!/bin/sh\n"})
	abs := filepath.Join(root, "script.sh")
	testutil.FailErr(t, "make read only", os.Chmod(abs, 0o455))

	result, err := NewSourceMutationService(nil, nil).MakeEditable(t.Context(), p, SourceMakeEditableRequest{
		RootID: "r1", Path: "script.sh", BaseSHA256: textfile.SHA256([]byte("#!/bin/sh\n")),
	})
	testutil.FailErr(t, "make editable", err)
	if result.PreviousMode != 0o455 || result.Mode != 0o655 || !result.Writable {
		t.Fatalf("result = %+v, want 0455 -> 0655 writable", result)
	}
	info, err := os.Stat(abs)
	testutil.FailErr(t, "stat result", err)
	if info.Mode().Perm() != 0o655 {
		t.Fatalf("mode = %o, want 655", info.Mode().Perm())
	}
	bytes, err := os.ReadFile(abs)
	testutil.FailErr(t, "read result", err)
	if string(bytes) != "#!/bin/sh\n" {
		t.Fatalf("content changed: %q", bytes)
	}
}

func TestMakeEditableIsIdempotentForMatchingBytes(t *testing.T) {
	p, _ := writeTestProject(t, map[string]string{"note.txt": "same\n"})
	request := SourceMakeEditableRequest{
		RootID: "r1", Path: "note.txt", BaseSHA256: textfile.SHA256([]byte("same\n")),
	}
	first, err := NewSourceMutationService(nil, nil).MakeEditable(t.Context(), p, request)
	testutil.FailErr(t, "first make editable", err)
	second, err := NewSourceMutationService(nil, nil).MakeEditable(t.Context(), p, request)
	testutil.FailErr(t, "second make editable", err)
	if !first.Writable || !second.Writable || second.PreviousMode != second.Mode {
		t.Fatalf("idempotent results = first %+v second %+v", first, second)
	}
}

func TestMakeEditableRejectsStaleBytes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows exposes the read-only attribute rather than Unix mode bits")
	}
	p, root := writeTestProject(t, map[string]string{"note.txt": "current\n"})
	abs := filepath.Join(root, "note.txt")
	testutil.FailErr(t, "make read only", os.Chmod(abs, 0o444))

	_, err := NewSourceMutationService(nil, nil).MakeEditable(t.Context(), p, SourceMakeEditableRequest{
		RootID: "r1", Path: "note.txt", BaseSHA256: textfile.SHA256([]byte("stale\n")),
	})
	if !errors.Is(err, ErrSourceWriteConflict) {
		t.Fatalf("error = %v, want ErrSourceWriteConflict", err)
	}
	info, statErr := os.Stat(abs)
	testutil.FailErr(t, "stat unchanged", statErr)
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("mode = %o, want unchanged 444", info.Mode().Perm())
	}
}

func TestMakeEditableRefusesSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires elevated privileges on some Windows hosts")
	}
	root := t.TempDir()
	out := filepath.Join(t.TempDir(), "outside.txt")
	testutil.FailErr(t, "seed target", os.WriteFile(out, []byte("safe\n"), 0o444))
	testutil.FailErr(t, "seed link", os.Symlink(out, filepath.Join(root, "alias.txt")))
	p := &Project{ID: "p1", Roots: []Root{{ID: "r1", Path: root, IsPrimary: true}}}
	_, err := NewSourceMutationService(nil, nil).MakeEditable(t.Context(), p, SourceMakeEditableRequest{
		RootID: "r1", Path: "alias.txt", BaseSHA256: textfile.SHA256([]byte("safe\n")),
	})
	if !errors.Is(err, ErrSourcePathDenied) {
		t.Fatalf("error = %v, want ErrSourcePathDenied", err)
	}
}

// The person's permission change is recorded as theirs, and undo and redo move
// the file between its two modes without touching later text.
func TestMakeEditableIsRecordedAndUndoable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows exposes the read-only attribute rather than Unix mode bits")
	}
	service, p, root, _ := sourceMutationFixture(t)
	abs := filepath.Join(root, "note.txt")
	testutil.FailErr(t, "write file", os.WriteFile(abs, []byte("text\n"), 0o444))
	_, err := service.MakeEditable(t.Context(), p, SourceMakeEditableRequest{
		RootID: p.Roots[0].ID, Path: "note.txt", BaseSHA256: textfile.SHA256([]byte("text\n")),
	})
	testutil.FailErr(t, "make editable", err)
	var origin, op string
	testutil.FailErr(t, "read the record", service.Journal.db.QueryRowContext(t.Context(),
		`SELECT o.origin, e.op FROM source_effects e JOIN source_operations o ON o.id = e.operation_id`).Scan(&origin, &op))
	if origin != "user" || op != "write" {
		t.Fatalf("record = %s %s, want a user write", origin, op)
	}
	testutil.FailErr(t, "edit later", os.WriteFile(abs, []byte("later\n"), 0o644))
	for _, step := range []struct {
		apply func(entry string) error
		mode  os.FileMode
	}{
		{func(entry string) error {
			_, err := service.Undo(t.Context(), uuid.NewString(), p, SourceHistoryMutationRequest{ExpectedEntryID: entry})
			return err
		}, 0o444},
		{func(entry string) error {
			_, err := service.Redo(t.Context(), uuid.NewString(), p, SourceHistoryMutationRequest{ExpectedEntryID: entry})
			return err
		}, 0o644},
	} {
		state, err := service.History.State(t.Context(), p.ID)
		testutil.FailErr(t, "read history", err)
		action := state.Undo
		if action == nil {
			action = state.Redo
		}
		if action == nil {
			t.Fatal("the permission change is not in the history")
		}
		testutil.FailErr(t, "move through history", step.apply(action.ID))
		info, err := os.Stat(abs)
		testutil.FailErr(t, "stat file", err)
		if info.Mode().Perm() != step.mode {
			t.Fatalf("mode = %o, want %o", info.Mode().Perm(), step.mode)
		}
		assertSourceHistoryFile(t, root, "note.txt", "later\n")
	}
}

func TestMakeEditableRefusesHardLinkedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows exposes the read-only attribute rather than Unix mode bits")
	}
	p, root := writeTestProject(t, map[string]string{"linked.txt": "text\n"})
	other := filepath.Join(t.TempDir(), "other.txt")
	testutil.FailErr(t, "make read only", os.Chmod(filepath.Join(root, "linked.txt"), 0o444))
	testutil.FailErr(t, "hard link", os.Link(filepath.Join(root, "linked.txt"), other))
	_, err := NewSourceMutationService(nil, nil).MakeEditable(t.Context(), p, SourceMakeEditableRequest{
		RootID: "r1", Path: "linked.txt", BaseSHA256: textfile.SHA256([]byte("text\n")),
	})
	if !errors.Is(err, fseffect.ErrHardLinked) {
		t.Fatalf("error = %v, want ErrHardLinked", err)
	}
	info, err := os.Stat(other)
	testutil.FailErr(t, "stat other name", err)
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("other name's mode = %o", info.Mode().Perm())
	}
}
