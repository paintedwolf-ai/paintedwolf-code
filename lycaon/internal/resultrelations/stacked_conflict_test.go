package resultrelations_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// act does to a result what a tool does: the worker's state admits it first.
func (h *host) act(t *testing.T, w *hired, op workerstate.Operation, do func(jobID string) error) error {
	t.Helper()
	service := workerops.Service{Reader: workerops.NewReader(h.records, h.services.Tasks, h.decisions, h.services.Queue.Branches, nil)}
	ref, unlock, err := service.Result(t.Context(), h.actor(), h.handle(t, w), op)
	if err != nil {
		return err
	}
	defer unlock()
	return do(ref.JobID)
}

// conflictsWithItsBase has a result that conflicts with the project since the
// result it builds on landed there.
func conflictsWithItsBase(t *testing.T, h *host) *hired {
	t.Helper()
	base := h.stage(t, "base", nil, map[string]string{"main.go": "package main // base\n"})
	child := h.stage(t, "child", base, map[string]string{"main.go": "package main // child\n", "gone.go": "package gone // child\n"})
	write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
	testutil.FailErr(t, "land the base", h.act(t, base, workerstate.OpPromote, func(job string) error {
		out, err := h.merge.PromoteOverlay(t.Context(), coordinator, job, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{
			{Path: "main.go", Content: "package main // both\n"},
		}})
		if err != nil {
			return err
		}
		if len(out.Rebased) != 1 || out.Rebased[0].Status != api.WorkerMergeStatusRebasing || len(out.Rebased[0].Conflicts) == 0 {
			t.Fatalf("landing the base says of the child %+v, want a conflict", out.Rebased)
		}
		return nil
	}))
	child.task, _ = h.services.Tasks.Get(child.task.ID)
	return child
}

// The landing of a base tells the coordinator that a result on it conflicts, and
// what to do about it. Each of those things works.
func TestAResultThatConflictsWithItsLandedBaseCanBeSettled(t *testing.T) {
	land := func(h *host, t *testing.T, child *hired, files ...string) error {
		return h.act(t, child, workerstate.OpPromote, func(job string) error {
			_, err := h.merge.PromoteOverlay(t.Context(), coordinator, job, api.PromoteOverlayInput{Resolutions: takeWorkers(files)})
			return err
		})
	}
	preview := func(h *host, t *testing.T, child *hired) error {
		return h.act(t, child, workerstate.OpPreview, func(job string) error {
			_, err := h.merge.PreviewForSession(t.Context(), coordinator, job, "", nil)
			return err
		})
	}
	for name, settle := range map[string]func(t *testing.T, h *host, child *hired){
		"landed with a resolution": func(t *testing.T, h *host, child *hired) {
			testutil.FailErr(t, "preview", preview(h, t, child))
			testutil.FailErr(t, "land", land(h, t, child, "main.go"))
			for file, want := range map[string]string{"main.go": "package main // child\n", "gone.go": "package gone // child\n"} {
				got, err := os.ReadFile(filepath.Join(h.roots["root-a"], file))
				testutil.FailErr(t, "read "+file, err)
				if string(got) != want {
					t.Errorf("%s holds %q, want %q", file, got, want)
				}
			}
		},
		"landed after the project changed again": func(t *testing.T, h *host, child *hired) {
			for _, file := range []string{"main.go", "gone.go"} {
				testutil.FailErr(t, "preview", preview(h, t, child))
				theirs := "package changed // " + file + ", someone else\n"
				write(t, filepath.Join(h.roots["root-a"], file), theirs)
				var reject *toolrejection.ToolReject
				if err := land(h, t, child, "main.go"); !errors.As(err, &reject) || reject.Code == policycode.OverlayPromoteNotPending {
					t.Fatalf("landing over a change of %s that nobody saw: %v", file, err)
				}
				got, err := os.ReadFile(filepath.Join(h.roots["root-a"], file))
				testutil.FailErr(t, "read "+file, err)
				if string(got) != theirs {
					t.Fatalf("%s holds %q, want %q", file, got, theirs)
				}
			}
			testutil.FailErr(t, "preview again", preview(h, t, child))
			testutil.FailErr(t, "land", land(h, t, child, "main.go", "gone.go"))
		},
		"rejected": func(t *testing.T, h *host, child *hired) {
			testutil.FailErr(t, "reject", h.act(t, child, workerstate.OpReject, func(job string) error {
				_, err := h.merge.RejectOverlay(t.Context(), coordinator, job, "no")
				return err
			}))
		},
		"reworked by its worker": func(t *testing.T, h *host, child *hired) {
			h.write(t, child, "main.go", "package main // someone else, child\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			child := conflictsWithItsBase(t, h)
			row, waits := h.order(t)[h.handle(t, child)]
			if !waits || text(row.Reason) != string(overlayplan.NeedsResolution) {
				t.Errorf("the plan says of the child %+v, want that it needs a resolution", row)
			}
			settle(t, h, child)
		})
	}
}

// Whatever state an open result is in, the coordinator can land it and can reject it.
// A landing that was cut off is put right by the host first.
func TestEveryOpenStateOfAResultHasAWayOn(t *testing.T) {
	for _, status := range api.AllWorkerMergeStatusValues() {
		if !status.IsInFlight() {
			continue
		}
		for op, do := range map[workerstate.Operation]func(t *testing.T, h *host, jobID string) error{
			workerstate.OpPromote: func(t *testing.T, h *host, jobID string) error {
				_, err := h.merge.PromoteOverlay(t.Context(), coordinator, jobID, api.PromoteOverlayInput{})
				return err
			},
			workerstate.OpReject: func(t *testing.T, h *host, jobID string) error {
				_, err := h.merge.RejectOverlay(t.Context(), coordinator, jobID, "no")
				return err
			},
		} {
			t.Run(string(status)+"/"+string(op), func(t *testing.T) {
				h := newHost(t)
				w := h.stage(t, "one", nil, map[string]string{"main.go": "package main // one\n"})
				testutil.FailErr(t, "set the state", h.merge.Store.SetMergeStatuses(t.Context(), []worker.MergeStatusUpdate{{JobID: w.task.ID, Status: status}}))
				if !status.IsUnclaimed() {
					testutil.FailErr(t, "recover the landing", h.merge.RecoverOrphanedMergeApplies(t.Context()))
				}
				testutil.FailErr(t, string(op), h.act(t, w, op, func(jobID string) error { return do(t, h, jobID) }))
			})
		}
	}
}
