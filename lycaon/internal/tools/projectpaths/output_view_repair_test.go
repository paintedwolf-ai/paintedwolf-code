package projectpaths_test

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
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNativeReadRepairsDeletedAndTamperedResultViewAfterRestart(t *testing.T) {
	dataDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	projectID := testdbseed.DefaultProjectID
	testdbseed.InsertProjectRoot(t, sqlDB, projectID, dataDir)
	sqlStore := store.NewSQL(sqlDB)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: projectID,
	}, projectID)
	testutil.FailErr(t, "create coordinator session", err)
	workerSess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: projectID,
	}, projectID)
	testutil.FailErr(t, "create worker session", err)

	folders := scratch.New(dataDir)
	ownDirs, err := folders.Ensure(sess.ID)
	testutil.FailErr(t, "ensure coordinator dirs", err)
	workerDirs, err := folders.Ensure(workerSess.ID)
	testutil.FailErr(t, "ensure worker dirs", err)

	payload := "{\n  \"recovered\": true\n}"
	hostDir, err := project.EnsureHostDataDir(dataDir, projectID)
	testutil.FailErr(t, "ensure host data dir", err)
	blobRel := tooloutput.ToolOutputSpillRelPath(payload)
	_, err = (blobstore.Store{Root: hostDir}).PutAt(t.Context(), blobRel, strings.NewReader(payload), bytebound.Materialization(64<<20))
	testutil.FailErr(t, "store blob", err)
	sum := sha256.Sum256([]byte(payload))

	mgr := outputviews.New(sqlDB, dataDir, outputviews.DefaultMaxSessionOutputBytes, nil)
	view, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID:      sess.ID,
		ProjectID:      projectID,
		OccurrenceKey:  "native-read-1",
		BlobRelPath:    blobRel,
		BlobSHA256:     hex.EncodeToString(sum[:]),
		Representation: "json",
		Complete:       true,
		RetainedBytes:  int64(len(payload)),
		OriginalBytes:  int64(len(payload)),
		Origin:         "tool_result",
		OutputDir:      ownDirs.Output,
	})
	testutil.FailErr(t, "publish view", err)

	// Delete derived view and simulate restart with fresh manager.
	derivedAbs := filepath.Join(ownDirs.Output, filepath.FromSlash(view.RelPath))
	testutil.FailErr(t, "delete derived view", os.Remove(derivedAbs))
	restarted := outputviews.New(sqlDB, dataDir, outputviews.DefaultMaxSessionOutputBytes, nil)

	ownTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: projectID},
		Host: tools.InvocationHost{
			HostDataDir:        hostDir,
			SessionScratchDir:  ownDirs.Scratch,
			SessionOutputDir:   ownDirs.Output,
			SessionOutputViews: restarted,
		},
	}
	resolved, err := projectpaths.ResolveRead(t.Context(), nil, ownTC, view.OutputPath)
	testutil.FailErr(t, "native ResolveRead repairs deleted view", err)
	got, err := resolved.ReadBounded(1 << 20)
	testutil.FailErr(t, "ReadBounded after repair", err)
	if string(got) != payload {
		t.Fatalf("got %q want %q", string(got), payload)
	}

	// Worker session cannot read coordinator's result view (worker isolation).
	workerTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: workerSess.ID, ParentSessionID: sess.ID, ProjectID: projectID},
		Host: tools.InvocationHost{
			HostDataDir:        hostDir,
			SessionScratchDir:  workerDirs.Scratch,
			SessionOutputDir:   workerDirs.Output,
			SessionOutputViews: restarted,
		},
	}
	_, err = projectpaths.ResolveRead(t.Context(), nil, workerTC, view.OutputPath)
	requireReject(t, err, policycode.CommandOutputReadUnavailable.String())

	// Writes to @output/results/... are refused.
	if _, err := projectpaths.ResolveWrite(t.Context(), nil, ownTC, view.OutputPath); err == nil {
		t.Fatal("ResolveWrite allowed write into @output/results")
	}

	// Missing backing blob + tampered derived view returns COMMAND_OUTPUT_READ_UNAVAILABLE.
	testutil.FailErr(t, "remove backing blob", os.Remove(tooloutput.DiskPath(hostDir, blobRel)))
	testutil.FailErr(t, "chmod derived", os.Chmod(derivedAbs, 0o600))
	testutil.FailErr(t, "tamper derived", os.WriteFile(derivedAbs, []byte("tampered"), 0o444))
	_, err = projectpaths.ResolveRead(t.Context(), nil, ownTC, view.OutputPath)
	requireReject(t, err, policycode.CommandOutputReadUnavailable.String())
}
