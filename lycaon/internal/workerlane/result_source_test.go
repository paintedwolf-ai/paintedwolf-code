package workerlane_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestReviewAndStackingSources(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"unchanged", "pending", "unknown", "landed", "rejected", "missing", "sealed"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAdmittedFixture(t)
			ctx := t.Context()
			exec := func(query string) {
				t.Helper()
				_, err := f.db.ExecContext(ctx, query)
				testutil.FailErr(t, "prepare result source", err)
			}
			if name != "unchanged" && name != "sealed" {
				exec("INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('result-1','job-1','complete','2026-11-12T00:00:00Z')")
			}
			switch name {
			case "missing":
				exec("DELETE FROM worker_rounds WHERE job_id='job-1'")
			case "unchanged":
				f.settleRound(t, "job-1", "result-1", "")
			case "sealed":
				f.settleRound(t, "job-1", "result-1", "cp-job-1")
			default:
				exec("UPDATE worker_rounds SET settled_at=created_at, legacy_folder_owners=1 WHERE job_id='job-1'")
				if name != "unknown" {
					exec("UPDATE worker_jobs SET merge_status='pending' WHERE id='job-1'")
				}
				if name == "landed" || name == "rejected" {
					change := workerrecords.Change{State: name}
					if name == "landed" {
						exec(`INSERT INTO landed_changes (id, worker_job_id, canonical_path, changed_paths_json, created_at) VALUES ('landing','job-1','/repo','["main.go"]','2026-11-12T00:00:00Z')`)
						change.LandedChangeID = "landing"
					}
					_, err := f.records.SetChange(ctx, f.actor, workerrecords.Op{ID: "decision"}, "result-1", change)
					testutil.FailErr(t, "decide on result", err)
				}
			}
			service := workerops.Service{Reader: workerops.Reader{Records: f.records}}
			subject, review := service.Review(ctx, f.actor, "result-1")
			h, stack := f.lanes.Handle(ctx, fakeCheckpoints{"cp-job-1": true}, f.actor, "result-1")
			var settled *workerops.ReviewSettledError
			switch name {
			case "missing":
				if !errors.Is(review, workerrecords.ErrResultNotFound) || !errors.Is(stack, workerrecords.ErrResultNotFound) {
					t.Fatalf("missing round: review=%v stack=%v", review, stack)
				}
			case "unchanged":
				if !errors.Is(review, workerops.ErrReviewNoChanges) || stack != nil || h.Changed() {
					t.Fatalf("unchanged: review=%v handle=%+v stack=%v", review, h, stack)
				}
			case "sealed":
				if review != nil || stack != nil || subject.CheckpointID != "cp-job-1" || h.CheckpointID != subject.CheckpointID {
					t.Fatalf("sealed: subject=%+v review=%v handle=%+v stack=%v", subject, review, h, stack)
				}
			default:
				if !errors.Is(stack, workerlane.ErrHandleStale) {
					t.Errorf("unsealed base: handle=%+v stack=%v", h, stack)
				}
				if name == "landed" || name == "rejected" {
					if !errors.As(review, &settled) || settled.Change != name {
						t.Fatalf("settled review=%v", review)
					}
				} else if review == nil || errors.Is(review, workerops.ErrReviewNoChanges) || errors.As(review, &settled) {
					t.Fatalf("unknown review source=%v", review)
				}
			}
		})
	}
}
