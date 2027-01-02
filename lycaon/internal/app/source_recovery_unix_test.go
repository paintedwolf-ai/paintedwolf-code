//go:build unix

package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBuildStartsWhenOneProjectFolderIsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	f := newSourceRecoveryApp(t)

	// Project 1: prepared rename inside a folder that will become unreadable.
	blockedDir := filepath.Join(f.project.Roots[0].Path, "blocked")
	testutil.FailErr(t, "mkdir blocked", os.MkdirAll(blockedDir, 0o700))
	testutil.FailErr(t, "seed blocked source", os.WriteFile(filepath.Join(blockedDir, "a.txt"), []byte("alpha"), 0o600))
	blockedID := interruptPreparedRename(t, f.app, f.project, "blocked/a.txt", "blocked/b.txt")

	// Project 2: prepared rename in a readable project.
	p2ID, p2Root := uuid.NewString(), t.TempDir()
	p2RootID := testdbseed.InsertProjectRoot(t, f.app.DB, p2ID, p2Root)
	p2 := &project.Project{ID: p2ID, Roots: []project.Root{{ID: p2RootID, ProjectID: p2ID, Path: p2Root, IsPrimary: true}}}
	testutil.FailErr(t, "seed readable source", os.WriteFile(filepath.Join(p2Root, "ok.txt"), []byte("beta"), 0o600))
	readableID := interruptPreparedRename(t, f.app, p2, "ok.txt", "moved.txt")

	testutil.FailErr(t, "make folder unreadable", os.Chmod(blockedDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDir, 0o700) })

	// First check the real start registry directly so we can inspect outcomes.
	report, err := f.app.recovery.Run(t.Context(), bootrecovery.PhaseBuild)
	testutil.FailErr(t, "run startup registry", err)
	if report.Err() != nil {
		t.Fatalf("build recovery failed on one unreadable folder: %v", report.Err())
	}
	var sawUnsettled bool
	for _, outcome := range report.Outcomes {
		switch outcome.Name {
		case "source-mutations":
			if outcome.Degraded() || outcome.Skipped() {
				t.Fatalf("source-mutations outcome = %+v, want non-degraded", outcome)
			}
			for _, item := range outcome.Unsettled {
				if item.ID == blockedID {
					sawUnsettled = true
				} else {
					t.Errorf("unexpected unsettled item: %+v", item)
				}
			}
		case "editor-documents", "source-file-requests":
			if outcome.Degraded() || outcome.Skipped() {
				t.Fatalf("dependent %s outcome = %+v, want completed", outcome.Name, outcome)
			}
		}
	}
	if !sawUnsettled {
		t.Fatalf("source-mutations did not report unreadable row %s in Unsettled", blockedID)
	}
	f.status(t, readableID, projectsource.SourceMutationFailed)
	f.status(t, blockedID, projectsource.SourceMutationPrepared)

	// Full Build startup must also succeed while the folder is unreadable.
	testutil.FailErr(t, "close app before unreadable restart", f.app.Close())
	f.app = nil
	f.start(t)
	f.status(t, blockedID, projectsource.SourceMutationPrepared)

	// Once the folder is readable again, the next start settles the open row.
	testutil.FailErr(t, "restore folder permissions", os.Chmod(blockedDir, 0o700))
	testutil.FailErr(t, "close app before readable restart", f.app.Close())
	f.app = nil
	f.start(t)
	f.status(t, blockedID, projectsource.SourceMutationFailed)
}

func interruptPreparedRename(t *testing.T, app *ServeApp, p *project.Project, from, to string) string {
	t.Helper()
	interrupted := errors.New("simulated crash before rename")
	ctx := projectsource.WithSourceEffect(t.Context(), func() error { panic(interrupted) })
	id := uuid.NewString()
	func() {
		defer func() {
			if got, ok := recover().(error); !ok || !errors.Is(got, interrupted) {
				t.Fatalf("simulated crash: %v", got)
			}
		}()
		_, _ = app.Server.Sources.Mutations.SourceMutations.Rename(ctx, id, p, projectsource.SourceRenameRequest{
			RootID: p.Roots[0].ID, From: from, To: to,
		})
	}()
	_, err := app.DB.ExecContext(t.Context(), `UPDATE source_mutations SET plan_json = json_set(plan_json, '$.effect_started', json('true')) WHERE id = ?`, id)
	testutil.FailErr(t, "mark rename effect started", err)
	return id
}
