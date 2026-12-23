package workerops_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Invariant I8: For workers with mixed histories (landed, shelved, open,
// unaccounted with no changes) across worker states, the operations
// workerstate.DeriveResult returns for each result are the exact ones
// admission accepts for that result and HistoryPaged reports. Reject and
// shelve are never admitted while a later round is unsettled.
func TestPerResultOperationsMatchAdmissionAcrossMixedHistory(t *testing.T) {
	setupMixed := func(t *testing.T) *fixture {
		t.Helper()
		f := newFixture(t)
		// Round 1: landed changes, accounted.
		f.round(t, "job-1", "complete", "cp-1")
		_, err := f.db.ExecContext(t.Context(), `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('lc-1', 'job-1', '/tmp/proj', ?)`, now())
		testutil.FailErr(t, "insert landed change", err)
		_, err = f.records.SetChange(t.Context(), f.coord, op("land-1"), "result-job-1", workerrecords.Change{State: workerrecords.ChangeLanded, LandedChangeID: "lc-1"})
		testutil.FailErr(t, "land round 1", err)
		_, err = f.records.AccountResult(t.Context(), f.coord, op("acct-1"), "result-job-1")
		testutil.FailErr(t, "account round 1", err)

		// Round 2: shelved changes (Shelve also accounts for it).
		_, err = f.svc.Instruct(t.Context(), f.coord, op("start-2"), workerops.Instruction{Worker: "surveyor", Instructions: "round 2"}, f.enqueue("job-2"))
		testutil.FailErr(t, "start round 2", err)
		f.settle(t, "job-2", "complete", "cp-2")
		_, err = f.svc.Shelve(t.Context(), f.coord, op("shelve-2"), "result-job-2", "hold")
		testutil.FailErr(t, "shelve round 2", err)

		// Round 3: open changes, unaccounted.
		_, err = f.svc.Instruct(t.Context(), f.coord, op("start-3"), workerops.Instruction{Worker: "surveyor", Instructions: "round 3"}, f.enqueue("job-3"))
		testutil.FailErr(t, "start round 3", err)
		f.settle(t, "job-3", "complete", "cp-3")

		// Round 4: no changes, unaccounted.
		_, err = f.svc.Instruct(t.Context(), f.coord, op("start-4"), workerops.Instruction{Worker: "surveyor", Instructions: "round 4"}, f.enqueue("job-4"))
		testutil.FailErr(t, "start round 4", err)
		f.settle(t, "job-4", "complete", "")
		return f
	}

	results := []string{"result-job-1", "result-job-2", "result-job-3", "result-job-4"}

	states := []struct {
		name           string
		laterUnsettled bool
		prepare        func(t *testing.T, f *fixture)
	}{
		{
			name:    "between_rounds",
			prepare: func(t *testing.T, f *fixture) {},
		},
		{
			name:           "working_later_round",
			laterUnsettled: true,
			prepare: func(t *testing.T, f *fixture) {
				_, err := f.svc.Instruct(t.Context(), f.coord, op("start-5"), workerops.Instruction{Worker: "surveyor", Instructions: "round 5"}, f.enqueue("job-5"))
				testutil.FailErr(t, "start round 5", err)
				f.jobs["job-5"].Status = api.WorkerStatusRunning
			},
		},
		{
			name:           "asking_later_round",
			laterUnsettled: true,
			prepare: func(t *testing.T, f *fixture) {
				_, err := f.svc.Instruct(t.Context(), f.coord, op("start-5"), workerops.Instruction{Worker: "surveyor", Instructions: "round 5"}, f.enqueue("job-5"))
				testutil.FailErr(t, "start round 5", err)
				f.jobs["job-5"].Status = api.WorkerStatusHeld
				f.dec["child"] = api.WorkerDecisionRequest{ChildSessionID: "child", WorkerID: "job-5", Question: "Which format?"}
			},
		},
		{
			name: "promotion_in_flight_on_round_3",
			prepare: func(t *testing.T, f *fixture) {
				f.jobs["job-3"].MergeStatus = api.WorkerMergeStatusApplying
			},
		},
		{
			name: "recovering",
			prepare: func(t *testing.T, f *fixture) {
				f.svc.Reader.Readiness = func(context.Context, workerrecords.Actor, string) (bool, error) { return true, nil }
			},
		},
		{
			name: "closed",
			prepare: func(t *testing.T, f *fixture) {
				_, err := f.records.Close(t.Context(), f.coord, op("close-w"), f.workerID, "done")
				testutil.FailErr(t, "close worker", err)
			},
		},
	}

	for _, sc := range states {
		t.Run(sc.name, func(t *testing.T) {
			f := setupMixed(t)
			sc.prepare(t, f)

			w, err := f.records.Worker(t.Context(), f.coord, f.workerID)
			testutil.FailErr(t, "worker", err)
			snap, err := f.svc.Reader.Read(t.Context(), f.coord, w)
			testutil.FailErr(t, "read", err)

			// HistoryPaged must report the exact same per-result operations for non-closed workers.
			if sc.name != "closed" {
				page, err := f.svc.HistoryPaged(t.Context(), f.coord, w.Name, workerops.HistoryQuery{Limit: 10})
				testutil.FailErr(t, "history paged", err)
				for _, resID := range results {
					wantOps, err := f.svc.Reader.ResultOps(t.Context(), snap, resID)
					testutil.FailErr(t, "result ops "+resID, err)
					if !slices.Equal(page.ResultOps[resID], wantOps) {
						t.Fatalf("%s history ResultOps = %v, want %v", resID, page.ResultOps[resID], wantOps)
					}
				}
			}

			for _, resID := range results {
				wantOps, err := f.svc.Reader.ResultOps(t.Context(), snap, resID)
				testutil.FailErr(t, "result ops "+resID, err)

				if sc.laterUnsettled {
					if slices.Contains(wantOps, workerstate.OpReject) || slices.Contains(wantOps, workerstate.OpShelve) {
						t.Fatalf("%s admitted reject/shelve while later round unsettled: %v", resID, wantOps)
					}
				}

				for _, opKind := range []workerstate.Operation{workerstate.OpPreview, workerstate.OpPromote, workerstate.OpReject} {
					ref, unlock, err := f.svc.Result(t.Context(), f.coord, resID, opKind)
					if slices.Contains(wantOps, opKind) {
						testutil.FailErr(t, resID+" "+string(opKind)+" admitted", err)
						unlock()
						if ref.ResultID != resID {
							t.Fatalf("ref.ResultID = %q, want %q", ref.ResultID, resID)
						}
					} else {
						var refusal *workerops.Refusal
						if sc.name == "closed" && errors.Is(err, workerrecords.ErrWorkerClosed) {
							continue
						}
						if !errors.As(err, &refusal) || !refusal.ResultScoped || !slices.Equal(refusal.ResultOps, wantOps) {
							t.Fatalf("%s %s err = %v, want result-scoped refusal with ops %v", resID, opKind, err, wantOps)
						}
					}
				}

				// Review admission must agree with wantOps while preserving ErrReviewNoChanges and ReviewSettledError.
				_, revErr := f.svc.Review(t.Context(), f.coord, resID)
				if slices.Contains(wantOps, workerstate.OpReview) {
					testutil.FailErr(t, resID+" review admitted", revErr)
				} else if revErr == nil {
					t.Fatalf("%s review succeeded, want error (ops=%v)", resID, wantOps)
				}
			}

			// Shelve admission on a fresh copy so shelving does not mutate state for later checks.
			for _, resID := range results {
				fCopy := setupMixed(t)
				sc.prepare(t, fCopy)
				wCopy, err := fCopy.records.Worker(t.Context(), fCopy.coord, fCopy.workerID)
				testutil.FailErr(t, "worker copy", err)
				snapCopy, err := fCopy.svc.Reader.Read(t.Context(), fCopy.coord, wCopy)
				testutil.FailErr(t, "read copy", err)
				wantOps, err := fCopy.svc.Reader.ResultOps(t.Context(), snapCopy, resID)
				testutil.FailErr(t, "result ops copy", err)

				_, shelveErr := fCopy.svc.Shelve(t.Context(), fCopy.coord, op("shelve-check-"+resID), resID, "defer")
				if slices.Contains(wantOps, workerstate.OpShelve) {
					testutil.FailErr(t, resID+" shelve admitted", shelveErr)
				} else if shelveErr == nil {
					t.Fatalf("%s shelve succeeded, want error (ops=%v)", resID, wantOps)
				}
			}
		})
	}
}
