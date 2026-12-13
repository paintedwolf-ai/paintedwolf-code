package toolhost

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOutputViewsPreLaunchRepairForPythonAndInstalledProgramAfterRestart(t *testing.T) {
	dataDir := t.TempDir()
	workspace := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	projectID := testdbseed.DefaultProjectID
	testdbseed.InsertProjectRoot(t, sqlDB, projectID, workspace)
	sqlStore := store.NewSQL(sqlDB)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: projectID,
	}, projectID)
	testutil.FailErr(t, "create session", err)

	dirs, err := scratch.New(dataDir).Ensure(sess.ID)
	testutil.FailErr(t, "ensure session dirs", err)

	payload := "{\n  \"status\": \"recovered-pre-launch\"\n}"
	hostDir, err := project.EnsureHostDataDir(dataDir, projectID)
	testutil.FailErr(t, "ensure host data dir", err)
	blobRel := tooloutput.ToolOutputSpillRelPath(payload)
	_, err = (blobstore.Store{Root: hostDir}).PutAt(t.Context(), blobRel, strings.NewReader(payload), bytebound.Materialization(64<<20))
	testutil.FailErr(t, "store retained blob", err)
	sum := sha256.Sum256([]byte(payload))

	mgr := outputviews.New(sqlDB, dataDir)
	view, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID:      sess.ID,
		ProjectID:      projectID,
		OccurrenceKey:  "prelaunch-1",
		BlobRelPath:    blobRel,
		BlobSHA256:     hex.EncodeToString(sum[:]),
		Representation: "json",
		Complete:       true,
		RetainedBytes:  int64(len(payload)),
		OriginalBytes:  int64(len(payload)),
		Origin:         "tool_result",
		OutputDir:      dirs.Output,
	})
	testutil.FailErr(t, "publish view", err)

	derivedAbs := filepath.Join(dirs.Output, filepath.FromSlash(view.RelPath))

	// 1. Delete derived view, restart manager, and build Portable Python request:
	// pre-launch boundary repairs the view before Python mounts @output read-only.
	testutil.FailErr(t, "delete derived view before python", os.Remove(derivedAbs))
	restarted := outputviews.New(sqlDB, dataDir)
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: projectID, Agent: "coordinator"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "primary", Label: "repo", Path: workspace}},
			ActiveRootID: "primary",
		},
		Host: tools.InvocationHost{
			HostDataDir:        hostDir,
			SessionScratchDir:  dirs.Scratch,
			SessionOutputDir:   dirs.Output,
			SessionOutputViews: restarted,
		},
	}
	pyReq := buildPortablePythonRequest(t.Context(), nil, pythonhttp.HTTPAuthority{}, nil, tc, "python", false)
	foundOutputRoot := false
	for _, root := range pyReq.Roots {
		if root.ID == projectroot.VirtualOutputLabel && root.ReadOnly {
			foundOutputRoot = true
		}
	}
	if !foundOutputRoot {
		t.Fatalf("python request missing read-only @output root: %+v", pyReq.Roots)
	}
	gotAfterPython, err := os.ReadFile(derivedAbs)
	testutil.FailErr(t, "read view repaired before python", err)
	if string(gotAfterPython) != payload {
		t.Fatalf("python pre-launch repair mismatch: got %q", string(gotAfterPython))
	}

	// 2. Tamper with derived view (same length), restart manager, and invoke
	// BindAgentLaunch (installed program pre-launch boundary): direct OS open sees repaired bytes.
	testutil.FailErr(t, "chmod derived", os.Chmod(derivedAbs, 0o600))
	testutil.FailErr(t, "tamper derived", os.WriteFile(derivedAbs, []byte(strings.Repeat("X", len(payload))), 0o444))
	tc.Host.SessionOutputViews = outputviews.New(sqlDB, dataDir)
	_, release, err := command.BindAgentLaunch(t.Context(), tc, "cat", "cat \"$output/"+view.RelPath+"\"", nil)
	testutil.FailErr(t, "BindAgentLaunch pre-launch repair", err)
	if release != nil {
		release(t.Context(), tools.AgentLaunchOutcome{})
	}
	gotAfterLaunch, err := os.ReadFile(derivedAbs)
	testutil.FailErr(t, "direct OS read after installed-program pre-launch repair", err)
	if string(gotAfterLaunch) != payload {
		t.Fatalf("installed program pre-launch repair mismatch: got %q", string(gotAfterLaunch))
	}
}
