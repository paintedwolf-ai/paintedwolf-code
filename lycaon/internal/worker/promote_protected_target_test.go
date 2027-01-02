//go:build darwin || linux

package worker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedProtectedTargetWorker(t *testing.T, rel string, mkdirOnly bool) (facts rootfacts.Facts, service *MergeService, jobID, okRel, okAbs string) {
	t.Helper()
	t.Setenv("LYCAON_CONFIG_DIR", "")
	facts = rootfacts.Install(t)
	ctx := t.Context()

	okRel = filepath.Join("work", "repo", "ok.txt")
	okAbs = filepath.Join(facts.Home, okRel)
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

	testutil.FailErr(t, "worker ok", os.WriteFile(filepath.Join(task.WorkspaceRoot, okRel), []byte("worker\n"), 0o644))
	branchBad := filepath.Join(task.WorkspaceRoot, filepath.FromSlash(rel))
	if mkdirOnly {
		testutil.FailErr(t, "worker bad mkdir", os.MkdirAll(branchBad, 0o700))
	} else {
		testutil.FailErr(t, "worker bad parent", os.MkdirAll(filepath.Dir(branchBad), 0o700))
		testutil.FailErr(t, "worker bad write", os.WriteFile(branchBad, []byte("pwned\n"), 0o600))
	}
	if won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); err != nil || !won {
		t.Fatalf("Complete: won=%v err=%v", won, err)
	}
	service = &MergeService{Queue: queue.reads, Branches: queue.Branches, Store: queueServices.Promotions, Reject: overlayRejectFormatter(t), DataDir: dataDir}
	return facts, service, id, filepath.ToSlash(okRel), okAbs
}

func TestPromoteOverlayRefusesProtectedTargetsAndAllowsDroppingThem(t *testing.T) {
	cases := []struct {
		name        string
		rel         string
		mkdirOnly   bool
		hostStorage bool
	}{
		{name: "control plane file", rel: ".config/paintedwolf/evil.txt", hostStorage: true},
		{name: "control plane dir", rel: ".config/paintedwolf/newdir", mkdirOnly: true, hostStorage: true},
		{name: "key material file", rel: ".ssh/authorized_keys", hostStorage: false},
		{name: "credential store file", rel: ".aws/credentials", hostStorage: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			facts, service, id, okRel, okAbs := seedProtectedTargetWorker(t, tc.rel, tc.mkdirOnly)

			// Preview without choices succeeds, lists the ordinary file as clean, and reports the protected one as a conflict.
			preview, err := service.PreviewForSession(ctx, "parent", id, PromoteDetailHunks, nil)
			testutil.FailErr(t, "PreviewForSession", err)
			if !slices.Contains(preview.CleanPaths, okRel) {
				t.Fatalf("preview.CleanPaths = %v, want %q", preview.CleanPaths, okRel)
			}
			if len(preview.Conflicts) != 1 || preview.Conflicts[0].Path != tc.rel {
				t.Fatalf("preview.Conflicts = %+v, want single conflict on %q", preview.Conflicts, tc.rel)
			}
			summary := strings.Join(preview.Conflicts[0].Summary, " ")
			if strings.Contains(summary, "read what is here") {
				t.Fatalf("conflict summary %q must not falsely claim unreadable permissions", summary)
			}
			if !strings.Contains(summary, "keep_ours") || !strings.Contains(summary, "drop") {
				t.Fatalf("conflict summary %q must name keep_ours/drop way out", summary)
			}
			if tc.hostStorage {
				if !strings.Contains(summary, "Painted Wolf Code's own storage") {
					t.Fatalf("host storage summary = %q, want mention of Painted Wolf Code's own storage", summary)
				}
				if strings.Contains(summary, "Approve exact-path") {
					t.Fatalf("host storage summary = %q, must not suggest approval", summary)
				}
			} else {
				if !strings.Contains(summary, "Approve exact-path write access") {
					t.Fatalf("protected path summary = %q, want mention of exact-path write approval", summary)
				}
			}
			var ready *api.WorkerReadyResolution
			for i := range preview.ReadyResolutions {
				if preview.ReadyResolutions[i].Path == tc.rel {
					ready = &preview.ReadyResolutions[i]
					break
				}
			}
			if ready == nil || ready.Action != api.WorkerPromoteResolutionActionDrop {
				t.Fatalf("ready resolution for %q = %+v, want drop", tc.rel, ready)
			}
			if !strings.Contains(ready.Advisory, "keep_ours or drop") || strings.Contains(ready.Advisory, "keep_theirs") {
				t.Fatalf("ready advisory = %q, want keep_ours or drop only", ready.Advisory)
			}

			// Landing without a choice reports OVERLAY_PROMOTE_CONFLICT naming the path and writes nothing.
			conflictOut, err := service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{})
			overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
			if !strings.Contains(err.Error(), tc.rel) {
				t.Fatalf("PromoteOverlay(%s) err = %q, want it to name %q", tc.rel, err.Error(), tc.rel)
			}
			if len(conflictOut.Conflicts) != 1 || conflictOut.Conflicts[0].Path != tc.rel {
				t.Fatalf("conflictOut.Conflicts = %+v, want %q", conflictOut.Conflicts, tc.rel)
			}

			targetBad := filepath.Join(facts.Home, filepath.FromSlash(tc.rel))
			if _, statErr := os.Lstat(targetBad); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("protected target %s exists after refused landing: %v", targetBad, statErr)
			}
			gotOK, err := os.ReadFile(okAbs)
			testutil.FailErr(t, "read ok after refusal", err)
			if string(gotOK) != "base\n" {
				t.Fatalf("ok.txt after refused landing = %q, want %q", gotOK, "base\n")
			}

			// Explicitly choosing keep_theirs on the protected path gives the same conflict again and writes nothing.
			_, err = service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{
				Resolutions: []api.WorkerPromoteResolution{{
					Path:   tc.rel,
					Action: api.WorkerPromoteResolutionActionKeepTheirs,
				}},
			})
			overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
			if !strings.Contains(err.Error(), tc.rel) {
				t.Fatalf("PromoteOverlay(%s, keep_theirs) err = %q, want it to name %q", tc.rel, err.Error(), tc.rel)
			}
			if _, statErr := os.Lstat(targetBad); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("protected target %s exists after keep_theirs refusal: %v", targetBad, statErr)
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

func TestPromoteOverlayExactPathApprovalOpensProtectedPathsOnly(t *testing.T) {
	cases := []struct {
		name     string
		rel      string
		tree     bool
		wantLand bool
	}{
		{name: "exact approval opens key material", rel: ".ssh/authorized_keys", wantLand: true},
		{name: "tree grant does not open key material", rel: ".ssh/authorized_keys", tree: true, wantLand: false},
		{name: "exact approval opens credential store", rel: ".aws/credentials", wantLand: true},
		{name: "host storage stays closed despite grant", rel: ".config/paintedwolf/evil.txt", wantLand: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			facts, service, id, _, okAbs := seedProtectedTargetWorker(t, tc.rel, false)
			targetAbs := filepath.Join(facts.Home, filepath.FromSlash(tc.rel))
			grantPath := targetAbs
			if tc.tree {
				grantPath = filepath.Dir(targetAbs)
			}
			service.PathGrants = func(sessionID, projectID string) []pathgrant.Path {
				if sessionID != "parent" || projectID != testdbseed.DefaultProjectID {
					return nil
				}
				return []pathgrant.Path{{Path: grantPath, Access: pathgrant.AccessWrite, Tree: tc.tree}}
			}

			res, err := service.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{})
			if !tc.wantLand {
				overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
				if _, statErr := os.Lstat(targetAbs); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("protected target %s exists after refused landing: %v", targetAbs, statErr)
				}
				return
			}
			testutil.FailErr(t, "PromoteOverlay with exact-path approval", err)
			if res.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("status = %q, want %q", res.Status, api.WorkerMergeStatusMerged)
			}
			gotTarget, err := os.ReadFile(targetAbs)
			testutil.FailErr(t, "read approved target", err)
			if string(gotTarget) != "pwned\n" {
				t.Fatalf("target = %q, want %q", gotTarget, "pwned\n")
			}
			gotOK, err := os.ReadFile(okAbs)
			testutil.FailErr(t, "read ok", err)
			if string(gotOK) != "worker\n" {
				t.Fatalf("ok.txt = %q, want %q", gotOK, "worker\n")
			}
		})
	}
}
