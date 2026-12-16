package sessions

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCI03OverlayRecoveryExclusionAndMixedSibling(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	files.index.register = func(context.Context, string) func() { return func() {} }
	files.index.coverage = func(string) repochange.CredentialWatchCoverage {
		return repochange.CredentialWatchCoverage{Watching: true, Registered: true, Complete: true, Incarnation: 19}
	}
	root := attachCredentialRoot(t, files)
	files.startCredentialIndex()
	t.Cleanup(func() { testutil.FailErr(t, "close index", files.closeCredentialIndex(context.Background())) })
	overlay := filepath.Join(root, ".paintedwolf")
	recovery := filepath.Join(overlay, "recovery")
	testutil.FailErr(t, "create recovery tree", os.MkdirAll(recovery, 0o700))
	testutil.FailErr(t, "seed private candidate", os.WriteFile(filepath.Join(recovery, ".env"), []byte("KEY=private-recovery-4121\n"), 0o600))
	testutil.FailErr(t, "baseline with recovery only", awaitCredentials(t.Context(), files))
	if got := rootCounters(files, "proj-1", "r1"); got.TotalDirectories != 2 || got.TotalCandidateOpens != 0 {
		t.Fatalf("recovery-only discovery visited %d dirs and opened %d candidates", got.TotalDirectories, got.TotalCandidateOpens)
	}
	testutil.FailErr(t, "add ordinary sibling", os.WriteFile(filepath.Join(overlay, ".env"), []byte("KEY=mixed-overlay-8131\n"), 0o600))
	repochange.NotifyCredential(t.Context(), repochange.Event{
		ProjectDir: root, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
		Changes: []repochange.WorktreeChange{{Path: ".paintedwolf", Kind: repochange.WorktreeChangeStructural}},
	})
	testutil.FailErr(t, "reconcile mixed overlay", awaitCredentials(t.Context(), files))
	if got := rootCounters(files, "proj-1", "r1"); got.TotalCandidateOpens != 1 {
		t.Fatalf("mixed overlay opened %d candidates, want one", got.TotalCandidateOpens)
	}
	if active := activeCredentialSecrets(files, "proj-1"); !active["mixed-overlay-8131"] || active["private-recovery-4121"] {
		t.Fatal("mixed overlay did not preserve the private recovery boundary")
	}
}
