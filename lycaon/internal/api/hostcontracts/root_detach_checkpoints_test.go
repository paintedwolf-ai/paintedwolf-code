package hostcontracts

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Two projects may reach one folder by two paths once it has moved behind a
// link. Its checkpoints go with the last project, not with the last spelling.
func TestCheckpointsOfASharedFolderOutliveTheFirstDetach(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	folder, moved, keep := filepath.Join(base, "folder"), filepath.Join(base, "moved"), filepath.Join(base, "keep")
	for _, dir := range []string{folder, keep} {
		testutil.FailErr(t, "create "+filepath.Base(dir), os.Mkdir(dir, 0o700))
	}
	sessions, dataDir := storetest.New(t), t.TempDir()
	reg := project.NewSQLRegistry(sessions.DB())
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{
		Core:    hostapi.CoreDependencies{Database: sessions.DB(), Store: sessions, Projects: reg},
		Storage: hostapi.StorageDependencies{DataDir: dataDir},
	}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)

	attach := func(name, path string) (projectID, rootID string) {
		t.Helper()
		p, err := reg.Create(t.Context(), project.CreateParams{Name: name, Roots: []project.AttachRootParams{{Path: keep}, {Path: path}}})
		testutil.FailErr(t, "create "+name, err)
		for _, root := range p.Roots {
			if root.Path == path {
				return p.ID, root.ID
			}
		}
		t.Fatalf("project %s has no root at the attached path", name)
		return "", ""
	}
	first, firstRoot := attach("first", folder)
	testutil.FailErr(t, "move folder", os.Rename(folder, moved))
	testutil.FailErr(t, "link its old path", os.Symlink(moved, folder))
	second, secondRoot := attach("second", moved)

	checkpoint := filepath.Join(enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(dataDir), moved), "saved")
	testutil.FailErr(t, "create checkpoint folder", os.MkdirAll(filepath.Dir(checkpoint), 0o700))
	testutil.FailErr(t, "save checkpoint", os.WriteFile(checkpoint, []byte("before"), 0o600))
	detach := func(projectID, rootID string) {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+projectID+"/roots/"+rootID, nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("detach = %d body = %s", rec.Code, rec.Body.String())
		}
		contractfixture.DrainBackground(t, srv)
	}

	detach(second, secondRoot)
	if _, err := os.Stat(checkpoint); err != nil {
		t.Fatalf("a folder that another project still has lost its checkpoints: %v", err)
	}
	detach(first, firstRoot)
	if _, err := os.Stat(checkpoint); !os.IsNotExist(err) {
		t.Fatalf("checkpoints of a folder that no project has are still there: %v", err)
	}
}
