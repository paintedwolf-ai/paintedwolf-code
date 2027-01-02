package sourceledger

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A withheld path keeps its identity in history with content not
// captured, while an ordinary path in the same root keeps its bytes.
func TestWithheldContentIsNeverRetained(t *testing.T) {
	store, ctx, _ := openLedgerOnDisk(t)
	store.SetContentWithheld(func(_ context.Context, projectID, rootID, rel string) (bool, error) {
		return projectID == "p1" && rootID == "r1" && rel == "id_ed25519", nil
	})
	secret := track(t, store, ctx, "id_ed25519", "private key\n")
	ordinary := track(t, store, ctx, "config", "Host example\n")

	for _, tc := range []struct {
		version  TrackedFile
		captured bool
	}{{secret, false}, {ordinary, true}} {
		row, err := store.queries.GetSourceVersion(ctx, tc.version.VersionID)
		testutil.FailErr(t, "load version", err)
		if got := row.CaptureState == "stored"; got != tc.captured {
			t.Errorf("%s: capture state %q, want captured=%v", row.Path, row.CaptureState, tc.captured)
		}
		if !tc.captured && row.CaptureReason != "content_not_captured" {
			t.Errorf("%s: capture reason %q", row.Path, row.CaptureReason)
		}
	}
	side, err := store.Comparisons.comparisonSide(ctx, "p1", secret.VersionID)
	testutil.FailErr(t, "comparison side", err)
	if side.Availability != api.SourceContentAvailabilityNotCaptured || side.Content != "" {
		t.Fatalf("withheld side = %+v, want content not captured", side)
	}
	if _, err := store.Content.GetSHA(sha("private key\n")); err == nil {
		t.Fatal("withheld bytes entered the content store")
	}
}

func track(t *testing.T, store *Store, ctx context.Context, rel, content string) TrackedFile {
	t.Helper()
	tracked, err := store.TrackFile(ctx, TrackInput{
		ProjectID: "p1", RootID: "r1", Path: rel, BranchID: sourcebranch.Trunk, EntryKind: EntryKindFile,
		SHA256: sha(content), Content: []byte(content), Size: int64(len(content)),
	})
	testutil.FailErr(t, "track "+rel, err)
	return tracked
}

func sha(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// A Git change that replaces an ignored file asks first whether its content is
// kept.
func TestGitMutationAsksWhatHistoryKeeps(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	store.Git.SetGitReader(&fakeGitReader{})
	store.SetContentWithheld(func(_ context.Context, projectID, rootID, rel string) (bool, error) {
		return projectID == "p1" && rootID == "r1" && rel == "id_ed25519", nil
	})
	invocation := store.Git.GitMutationContext(ctx, "p1", onDiskRoots(root), Contributor{})
	for path, want := range map[string]bool{"id_ed25519": false, "config": true} {
		kept, err := gitstate.KeepsContent(invocation, root, path)
		testutil.FailErr(t, "ask for "+path, err)
		if kept != want {
			t.Errorf("history keeps %s = %v, want %v", path, kept, want)
		}
	}
	if _, err := gitstate.KeepsContent(invocation, t.TempDir(), "config"); err == nil {
		t.Error("a folder outside the project has a history")
	}
}
