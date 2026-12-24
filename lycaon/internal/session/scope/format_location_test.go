package scope

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The file a failed turn offers to open is the copy the turn read: the
// checkout's own for a chat that works in a worktree.
func TestFormatErrorIsLocatedInTheCopyTheChatReads(t *testing.T) {
	top, worktree, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
	testutil.FailErr(t, "mark the repository", os.Mkdir(filepath.Join(top, ".git"), 0o755))
	testutil.FailErr(t, "create the second folder", os.Mkdir(filepath.Join(top, "service"), 0o755))
	sessions := map[string]*api.Session{
		"plain": {ID: "plain", ProjectID: "p1"},
		"bound": {ID: "bound", ProjectID: "p1"},
	}
	svc := New(fakeScopeStore{sessions: sessions, bindings: map[string]*store.WorktreeBinding{
		"bound": {WorktreeID: "w1", SessionID: "bound", Toplevel: top, WorktreePath: worktree, Branch: "work"},
	}})
	svc.SetProjects(fakeProjects{"p1": {ID: "p1", Roots: []project.Root{
		{ID: "r1", ProjectID: "p1", Path: top, IsPrimary: true},
		{ID: "r2", ProjectID: "p1", Path: filepath.Join(top, "service")},
	}}})
	for _, row := range []struct {
		session, root, wantRoot, wantWorktree string
	}{
		{"plain", top, "r1", ""},
		{"plain", filepath.Join(top, "service"), "r2", ""},
		{"bound", worktree, "r1", "w1"},
		{"bound", filepath.Join(worktree, "service"), "r2", "w1"},
		{"plain", worktree, "", ""},
		{"bound", elsewhere, "", ""},
	} {
		fault := &settingsoverlay.FormatError{Path: settingsoverlay.FormatPath(row.root), Fault: settingsoverlay.FormatFaultMissing}
		err := svc.LocateFormatError(t.Context(), sessions[row.session], fault)
		var got *settingsoverlay.FormatError
		if !errors.As(err, &got) {
			t.Fatalf("%s in %s lost its format error: %v", row.session, row.root, err)
		}
		if row.wantRoot == "" {
			if got.File != nil {
				t.Errorf("%s: a file outside its folders is located at %+v", row.session, got.File)
			}
			continue
		}
		want := api.NavigationTarget{
			ProjectID: "p1", RootID: row.wantRoot, WorktreeID: row.wantWorktree,
			Path: settingsoverlay.Rel(settingsoverlay.FormatFileName), EntryKind: api.NavigationEntryKindFile,
		}
		if got.File == nil || *got.File != want {
			t.Errorf("%s in %s: file = %+v, want %+v", row.session, row.root, got.File, want)
		}
	}
}
