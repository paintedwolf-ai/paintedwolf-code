package sourceledger

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"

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

// Whichever way bytes reach history, those of a withheld path stay out, and an
// unanswered rule keeps nothing.
func TestCommandWindowsRetainNoWithheldContent(t *testing.T) {
	unanswered := errors.New("rule cannot be read")
	for name, answer := range map[string]error{"withheld": nil, "unanswered": unanswered} {
		t.Run(name, func(t *testing.T) {
			ledger := openDiskLedger(t)
			outside := outsideDir(t)
			secrets := map[string]string{
				"r1": "id_ed25519", outsideRoot(t, ledger.store, t.Context()): outsideRel(t, filepath.Join(outside, "id_rsa")),
			}
			ledger.store.SetContentWithheld(func(_ context.Context, _, rootID, rel string) (bool, error) {
				if secrets[rootID] != rel {
					return false, nil
				}
				return answer == nil, answer
			})
			writeRootFile(t, ledger.root, "id_ed25519", "project key\n")
			writeRootFile(t, ledger.root, "config", "ordinary\n")
			writeRootFile(t, outside, "id_rsa", "outside key\n")
			window, err := ledger.store.Commands.OpenCommandWindow(t.Context(), CommandWindowInput{
				ProjectID: "p1", Roots: onDiskRoots(ledger.root), Outside: []OutsideRootSpec{{Path: outside}}, ToolName: "command",
			})
			if !errors.Is(err, answer) {
				t.Fatalf("open = %v, want %v", err, answer)
			}
			if answer == nil {
				testutil.FailErr(t, "close window", window.Close(t.Context()))
				if _, err := ledger.store.Content.GetSHA(sha("ordinary\n")); err != nil {
					t.Fatalf("ordinary content: %v", err)
				}
			}
			for _, content := range []string{"project key\n", "outside key\n"} {
				if _, err := ledger.store.Content.GetSHA(sha(content)); err == nil {
					t.Fatalf("%q entered the content store", content)
				}
			}
		})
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
