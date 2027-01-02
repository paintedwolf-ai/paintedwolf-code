//go:build darwin || linux

package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromoteOverlayRefusesProtectedTargetsAndAllowsDroppingThem(t *testing.T) {
	cases := []struct {
		name      string
		rel       string
		mkdirOnly bool
	}{
		{name: "control plane file", rel: ".config/paintedwolf/evil.txt"},
		{name: "control plane dir", rel: ".config/paintedwolf/newdir", mkdirOnly: true},
		{name: "key material file", rel: ".ssh/authorized_keys"},
		{name: "credential store file", rel: ".aws/credentials"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LYCAON_CONFIG_DIR", "")
			facts := rootfacts.Install(t)
			ctx := t.Context()

			okRel := filepath.Join("work", "repo", "ok.txt")
			okAbs := filepath.Join(facts.Home, okRel)
			testutil.FailErr(t, "seed ok", os.WriteFile(okAbs, []byte("base\n"), 0o644))

			database := testdbfixture.Open(t, "store.db")
			testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", facts.Home)
			testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
			dataDir := testbaseline.DataDir(t, database)

			selector := platform.NewSelector(platform.Config{})
			selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
				return adapter.BudgetFact{Class: class, Limit: 1 << 20, EntryCost: 1}
			}
			selector.Confinement = nil
			manager := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), selector, workspace.Filesystem{})
			queueServices := NewSQLServices(database, 4)
			queue := queueServices.Queue
			queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
			queue.Branches.SetWorkerWorkspaceManager(manager)

			id, err := queue.Enqueue(ctx, api.WorkerTask{
				ParentSessionID: "parent",
				ProjectID:       testdbseed.DefaultProjectID,
				WorkspacePath:   facts.Home,
				WorkspaceRootID: "root-id",
				Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
				AgentType:       "implementer",
				Prompt:          "edit",
				Brief:           "edit",
			})
			testutil.FailErr(t, "enqueue", err)

			next, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim next", err)
			task, err := queue.Branches.ClaimWorkerBranch(ctx, id)
			testutil.FailErr(t, "claim branch", err)
			task.ClaimToken = next.ClaimToken

			// Worker edits an ordinary file and a protected path inside its isolated branch.
			testutil.FailErr(t, "worker ok", os.WriteFile(filepath.Join(task.WorkspaceRoot, okRel), []byte("worker\n"), 0o644))
			branchBad := filepath.Join(task.WorkspaceRoot, filepath.FromSlash(tc.rel))
			if tc.mkdirOnly {
				testutil.FailErr(t, "worker bad mkdir", os.MkdirAll(branchBad, 0o700))
			} else {
				testutil.FailErr(t, "worker bad parent", os.MkdirAll(filepath.Dir(branchBad), 0o700))
				testutil.FailErr(t, "worker bad write", os.WriteFile(branchBad, []byte("pwned\n"), 0o600))
			}
			if won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
				t.Fatalf("Complete: won=%v err=%v", won, err)
			}

			service := &MergeService{Queue: queue.reads, Branches: queue.Branches, Store: queueServices.Promotions, DataDir: dataDir}
			_, err = service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{})
			if !errors.Is(err, layeredfs.ErrInvalidRoot) {
				t.Fatalf("PromoteOverlay(%s) err = %v, want layeredfs.ErrInvalidRoot", tc.rel, err)
			}
			if !strings.Contains(err.Error(), tc.rel) {
				t.Fatalf("PromoteOverlay(%s) err = %q, want it to name %q", tc.rel, err.Error(), tc.rel)
			}

			// Nothing landed on the refused attempt.
			targetBad := filepath.Join(facts.Home, filepath.FromSlash(tc.rel))
			if _, statErr := os.Lstat(targetBad); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("protected target %s exists after refused landing: %v", targetBad, statErr)
			}
			gotOK, err := os.ReadFile(okAbs)
			testutil.FailErr(t, "read ok after refusal", err)
			if string(gotOK) != "base\n" {
				t.Fatalf("ok.txt after refused landing = %q, want %q", gotOK, "base\n")
			}

			// Explicitly choosing keep_theirs on the protected path must still be refused.
			_, err = service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{
				Resolutions: []api.WorkerPromoteResolution{{
					Path:   tc.rel,
					Action: api.WorkerPromoteResolutionActionKeepTheirs,
				}},
			})
			if !errors.Is(err, layeredfs.ErrInvalidRoot) {
				t.Fatalf("PromoteOverlay(%s, keep_theirs) err = %v, want layeredfs.ErrInvalidRoot", tc.rel, err)
			}

			// Dropping the protected path lets the rest of the landing succeed.
			res, err := service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{
				Resolutions: []api.WorkerPromoteResolution{{
					Path:   tc.rel,
					Action: api.WorkerPromoteResolutionActionDrop,
				}},
			})
			testutil.FailErr(t, "promote after dropping protected path", err)
			if res.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("status = %q, want %q", res.Status, api.WorkerMergeStatusMerged)
			}
			if _, statErr := os.Lstat(targetBad); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("protected target %s exists after dropped landing: %v", targetBad, statErr)
			}
			gotOK, err = os.ReadFile(okAbs)
			testutil.FailErr(t, "read ok after drop", err)
			if string(gotOK) != "worker\n" {
				t.Fatalf("ok.txt after dropped landing = %q, want %q", gotOK, "worker\n")
			}
		})
	}
}
