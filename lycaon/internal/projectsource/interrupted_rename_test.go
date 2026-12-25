package projectsource

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// A rename that reached the disk is recorded after a stop even when another
// file has taken the old path since. The moved entry tells it from a rename
// that never ran.
func TestInterruptedRenameIsKnownByItsEntry(t *testing.T) {
	content := []byte("text\n")
	stops := map[string]func(*testing.T, *SourceMutationService, *project.Project, string) string{
		"person": func(t *testing.T, service *SourceMutationService, p *project.Project, _ string) string {
			id := uuid.NewString()
			_, err := service.Journal.db.ExecContext(t.Context(), `CREATE TRIGGER stop_rename BEFORE UPDATE ON source_mutations WHEN NEW.status='file_applied' BEGIN SELECT RAISE(ABORT,'stopped'); END`)
			testutil.FailErr(t, "prepare the stop", err)
			if _, err := service.Rename(t.Context(), id, p, SourceRenameRequest{RootID: p.Roots[0].ID, From: "a.txt", To: "b.txt"}); err == nil {
				t.Fatal("the rename did not stop")
			}
			_, err = service.Journal.db.ExecContext(t.Context(), `DROP TRIGGER stop_rename`)
			testutil.FailErr(t, "end the stop", err)
			return id
		},
		"agent": func(t *testing.T, service *SourceMutationService, p *project.Project, root string) string {
			sha, from, to := textfile.SHA256(content), filepath.Join(root, "a.txt"), filepath.Join(root, "b.txt")
			pending, err := service.PrepareEffect(t.Context(), sourceeffect.Plan{
				Record: sourceledger.RecordInput{
					RecordLocation: sourceledger.RecordLocation{RootID: p.Roots[0].ID, Path: "b.txt", FromRootID: p.Roots[0].ID, FromPath: "a.txt", EntryKind: sourceledger.EntryKindFile},
					ProjectID:      p.ID, Op: api.SourceChangeOpRename, Origin: api.SourceChangeOriginAgent,
					Before: content, After: content, BeforeSHA256: sha, AfterSHA256: sha, ToolName: "move", ToolCallID: "call-1",
				},
				Change: sourcefeed.Change{ProjectID: p.ID, RootID: p.Roots[0].ID, Path: "b.txt", FromPath: "a.txt", WorkspaceID: p.WorkspaceID(), WorkspaceKind: api.SourceWorkspaceKindProject,
					Op: api.SourceChangeOpRename, Origin: api.SourceChangeOriginAgent, AbsPath: to, FromAbsPath: from},
				Target: fseffect.Location{Root: root, Rel: "b.txt"}, From: fseffect.Location{Root: root, Rel: "a.txt"},
			})
			testutil.FailErr(t, "prepare the rename", err)
			testutil.FailErr(t, "rename", os.Rename(from, to))
			return pending.ID()
		},
	}
	for mover, stop := range stops {
		t.Run(mover, func(t *testing.T) {
			service, p, root, _ := sourceMutationFixture(t)
			testutil.FailErr(t, "write the file", os.WriteFile(filepath.Join(root, "a.txt"), content, 0o600))
			id := stop(t, service, p, root)
			testutil.FailErr(t, "take the old path", os.WriteFile(filepath.Join(root, "a.txt"), []byte("another file\n"), 0o600))

			restarted := NewSourceMutationService(service.Journal.db, service.settlement.recorder.(*sourceledger.Store))
			testutil.FailErr(t, "recover", restarted.Recover(t.Context()))
			row, found, err := restarted.Journal.load(t.Context(), id)
			testutil.FailErr(t, "read the operation", err)
			if !found || row.Status != SourceMutationCommitted {
				t.Fatalf("the rename ended as %s: %s", row.Status, row.Error)
			}
			for name, want := range map[string]string{"a.txt": "another file\n", "b.txt": string(content)} {
				got, err := os.ReadFile(filepath.Join(root, name))
				testutil.FailErr(t, "read "+name, err)
				if string(got) != want {
					t.Fatalf("%s holds %q", name, got)
				}
			}
		})
	}
}
