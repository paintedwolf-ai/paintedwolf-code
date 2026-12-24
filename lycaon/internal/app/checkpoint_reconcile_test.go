package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/scanning"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The clean-up at start and the daily one share this pass. It keeps what an
// attached root saved, also when somebody typed its path in other letters.
func TestStoreCoupledCleanUpKeepsCheckpointsOfAttachedRoots(t *testing.T) {
	dataDir, store := t.TempDir(), testdbfixture.Open(t, "store.db")
	registry := project.NewSQLRegistry(store)
	base := t.TempDir()
	p, err := registry.Create(t.Context(), project.CreateParams{Name: "p", Roots: []project.AttachRootParams{{Path: testutil.FolderTypedInOtherLetters(t, base)}}})
	testutil.FailErr(t, "create project", err)
	checkpoints := enginepaths.SessionCheckpointsRootUnder(dataDir)
	attached := enginepaths.ProjectCheckpointDir(checkpoints, p.Roots[0].Path)
	orphan := enginepaths.ProjectCheckpointDir(checkpoints, filepath.Join(base, "nobody"))
	for _, dir := range []string{attached, orphan} {
		testutil.FailErr(t, "save checkpoints", os.MkdirAll(dir, 0o700))
	}
	builder := &serveBuilder{
		storage:  persistence.Runtime{Database: store, Directory: dataDir, Projects: registry},
		scanning: &scanning.Runtime{Store: scan.NewSQLStore(store)},
	}
	testutil.FailErr(t, "reconcile", reconcileStoreCoupledStorage(builder, t.Context()))
	if _, err := os.Stat(attached); err != nil {
		t.Fatalf("an attached root lost its checkpoints: %v", err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("checkpoints of a folder that nobody has are still there: %v", err)
	}
}
