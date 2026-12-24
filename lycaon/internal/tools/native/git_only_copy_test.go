package native

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// A Git change asks for consent to permanent loss exactly when neither Git nor
// source history would still have the text it takes away.
func TestGitChangeAsksBeforeLosingTheOnlyCopy(t *testing.T) {
	t.Parallel()
	large := bytes.Repeat([]byte("large\n"), sourceblob.MaxRevisionContentBytes/4)
	operate := func(req git.OperationRequest) func(context.Context, GitMutations, tools.ToolContext) error {
		return func(ctx context.Context, m GitMutations, tc tools.ToolContext) error {
			_, err := m.Operate(ctx, tc, req)
			return err
		}
	}
	clean := operate(git.OperationRequest{Kind: "clean"})
	reset := operate(git.OperationRequest{Kind: "reset", Mode: "hard", Ref: "HEAD"})
	stash := operate(git.OperationRequest{Kind: "stash", Action: "save", IncludeUntracked: true})
	checkout := operate(git.OperationRequest{Kind: "checkout", Branch: "tracks-it"})
	restore := func(ctx context.Context, m GitMutations, tc tools.ToolContext) error {
		_, err := m.Restore(ctx, tc, git.GitRestoreOpts{Paths: []string{"tracked.txt"}, Worktree: true})
		return err
	}
	for _, tc := range []struct {
		name, path string
		body       []byte
		change     func(context.Context, GitMutations, tools.ToolContext) error
		lost       bool
	}{
		{"untracked text", "new.txt", []byte("draft\n"), clean, false},
		{"untracked and too large for history", "new.bin", large, clean, true},
		{"untracked and withheld from history", "withheld.txt", []byte("draft\n"), clean, true},
		{"edited text", "tracked.txt", []byte("edit\n"), reset, false},
		{"edited and too large for history", "tracked.txt", large, reset, true},
		{"restored text", "tracked.txt", []byte("edit\n"), restore, false},
		{"restored over a text too large for history", "tracked.txt", large, restore, true},
		{"ignored and replaced by a branch that tracks it", "ignored.bin", large, checkout, true},
		{"stashed", "new.bin", large, stash, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newNativeWalkFixture(t)
			f.ledger.SetContentWithheld(func(_ context.Context, _, _, rel string) bool { return rel == "withheld.txt" })
			testutil.FailErr(t, "write the committed file", os.WriteFile(filepath.Join(f.dir, "tracked.txt"), []byte("committed\n"), 0o644))
			gittest.CommitAll(t, f.dir, "Initial")
			gittest.Run(t, f.dir, "branch", "-M", "main")
			gittest.Run(t, f.dir, "checkout", "-b", "tracks-it")
			testutil.FailErr(t, "write the branch's file", os.WriteFile(filepath.Join(f.dir, "ignored.bin"), []byte("tracked\n"), 0o644))
			gittest.CommitAll(t, f.dir, "Track it")
			gittest.Run(t, f.dir, "checkout", "main")
			testutil.FailErr(t, "ignore it here", os.WriteFile(filepath.Join(f.dir, ".git", "info", "exclude"), []byte("ignored.bin\n"), 0o644))
			path := filepath.Join(f.dir, tc.path)
			testutil.FailErr(t, "write uncommitted text", os.WriteFile(path, tc.body, 0o644))
			mutations := GitMutations{Git: f.manager, Boundary: nativefixture.Boundary(t)}

			// Nobody can consent without a reviewer, so a permanent loss is refused.
			err := tc.change(t.Context(), mutations, f.tc)
			if !tc.lost {
				testutil.FailErr(t, "change a file whose text is kept", err)
				return
			}
			if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.SourceRecoveryApprovalUnavailable {
				t.Fatalf("change without consent = %v", err)
			}
			assertFileBytes(t, path, tc.body)

			asked := 0
			f.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
				for _, change := range changes {
					if change.RecoveryLoss {
						asked++
					}
				}
				return nil
			}
			testutil.FailErr(t, "change with consent", tc.change(t.Context(), mutations, f.tc))
			if asked != 1 {
				t.Fatalf("consent asked for %d files, want 1", asked)
			}
		})
	}
}
