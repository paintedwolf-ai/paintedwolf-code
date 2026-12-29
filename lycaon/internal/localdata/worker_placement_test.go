package localdata

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

// registerPlacements writes one reachable folder holding a branch and one absent
// folder, in the on-disk shapes the registry reads.
func registerPlacements(t *testing.T, state string) (folder string) {
	t.Helper()
	folder = filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(1, state))
	tree := filepath.Join(enginepaths.WorkerBranchesRootUnder(folder), "0123456789abcdef", "here")
	testutil.FailErr(t, "create tree", os.MkdirAll(tree, 0o700))
	testutil.FailErr(t, "write tree", os.WriteFile(filepath.Join(tree, "a.txt"), []byte("12345"), 0o600))
	marker, err := json.Marshal(map[string]any{"format_version": 1, "id": "here", "state_key": enginepaths.ProjectKey(state)})
	testutil.FailErr(t, "encode marker", err)
	testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(folder, "placement.json"), marker, 0o600))
	registry, err := json.Marshal(map[string]any{
		"format_version": 1,
		"folders": []map[string]any{
			{"id": "here", "path": folder, "volume_root": filepath.Dir(folder), "kind": "volume_root"},
			{"id": "gone", "path": filepath.Join(t.TempDir(), "absent"), "volume_root": "/absent", "kind": "volume_root"},
		},
		"branches": map[string]string{"0123456789abcdef/here": "here", "0123456789abcdef/gone": "gone"},
	})
	testutil.FailErr(t, "encode registry", err)
	testutil.FailErr(t, "write registry", os.WriteFile(filepath.Join(state, enginepaths.WorkerPlacementsFileName), registry, 0o600))
	return folder
}

func TestWorkerBranchesBucketWithoutAnEngineFindsPlacedBranches(t *testing.T) {
	state := t.TempDir()
	folder := registerPlacements(t, state)
	registry, err := New(state)
	testutil.FailErr(t, "registry", err)
	status, err := registry.Status(t.Context(), BucketWorkerBranches)
	testutil.FailErr(t, "status", err)
	if !status.Present || !status.Rebuildable || status.Bytes != 5 || status.Unavailable != 1 {
		t.Fatalf("status = %+v", status)
	}
	testutil.FailErr(t, "clear", registry.ClearOne(t.Context(), BucketWorkerBranches))
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatalf("clear left the reachable folder: %v", err)
	}
	status, err = registry.Status(t.Context(), BucketWorkerBranches)
	testutil.FailErr(t, "status after clear", err)
	if status.Present || !status.Rebuildable || status.Unavailable != 1 {
		t.Fatalf("status after clear = %+v", status)
	}
}

func findBucketStatus(t *testing.T, rows []Status, id string) Status {
	t.Helper()
	for _, row := range rows {
		if row.ID == id {
			return row
		}
	}
	t.Fatalf("bucket %q missing from StatusAll", id)
	return Status{}
}

func TestWorkerBranchesAndSessionScratchRebuildableClassificationAcrossStatusAndStatusAll(t *testing.T) {
	t.Run("fallback_empty_ordinary_and_unavailable", func(t *testing.T) {
		state := t.TempDir()
		reg, err := New(state)
		testutil.FailErr(t, "registry", err)

		// Empty state: worker_branches is rebuildable, session_scratch is not.
		wb, err := reg.Status(t.Context(), BucketWorkerBranches)
		testutil.FailErr(t, "empty worker_branches status", err)
		if wb.Present || !wb.Rebuildable || wb.Bytes != 0 || wb.Unavailable != 0 {
			t.Fatalf("empty worker_branches Status = %+v", wb)
		}
		all, err := reg.StatusAll(t.Context())
		testutil.FailErr(t, "empty StatusAll", err)
		if got := findBucketStatus(t, all, BucketWorkerBranches); got != wb {
			t.Fatalf("empty worker_branches StatusAll = %+v, want %+v", got, wb)
		}
		ss, err := reg.Status(t.Context(), BucketSessionScratch)
		testutil.FailErr(t, "empty session_scratch status", err)
		if ss.Present || ss.Rebuildable || ss.Bytes != 0 {
			t.Fatalf("empty session_scratch Status = %+v", ss)
		}
		if got := findBucketStatus(t, all, BucketSessionScratch); got != ss {
			t.Fatalf("empty session_scratch StatusAll = %+v, want %+v", got, ss)
		}

		// Populate ordinary local worker branch tree and session scratch data.
		localTree := filepath.Join(enginepaths.WorkerBranchesRootUnder(state), "proj-local", "job-1")
		testutil.FailErr(t, "mkdir local branch", os.MkdirAll(localTree, 0o700))
		testutil.FailErr(t, "write local branch", os.WriteFile(filepath.Join(localTree, "diff.txt"), []byte("1234567"), 0o600))
		scratchDir := filepath.Join(enginepaths.ScratchRootUnder(state), "sess-1")
		testutil.FailErr(t, "mkdir scratch", os.MkdirAll(scratchDir, 0o700))
		testutil.FailErr(t, "write scratch", os.WriteFile(filepath.Join(scratchDir, "note.txt"), []byte("scratch-bytes"), 0o600))

		wb, err = reg.Status(t.Context(), BucketWorkerBranches)
		testutil.FailErr(t, "ordinary worker_branches status", err)
		if !wb.Present || !wb.Rebuildable || wb.Bytes != 7 || wb.Unavailable != 0 {
			t.Fatalf("ordinary worker_branches Status = %+v", wb)
		}
		all, err = reg.StatusAll(t.Context())
		testutil.FailErr(t, "ordinary StatusAll", err)
		if got := findBucketStatus(t, all, BucketWorkerBranches); got != wb {
			t.Fatalf("ordinary worker_branches StatusAll = %+v, want %+v", got, wb)
		}
		ss, err = reg.Status(t.Context(), BucketSessionScratch)
		testutil.FailErr(t, "populated session_scratch status", err)
		if !ss.Present || ss.Rebuildable || ss.Bytes != int64(len("scratch-bytes")) {
			t.Fatalf("populated session_scratch Status = %+v", ss)
		}
		if got := findBucketStatus(t, all, BucketSessionScratch); got != ss {
			t.Fatalf("populated session_scratch StatusAll = %+v, want %+v", got, ss)
		}

		// Add placed reachable + unavailable entries on fallback path.
		registerPlacements(t, state)
		wb, err = reg.Status(t.Context(), BucketWorkerBranches)
		testutil.FailErr(t, "placed worker_branches status", err)
		if !wb.Present || !wb.Rebuildable || wb.Bytes != 12 || wb.Unavailable != 1 {
			t.Fatalf("placed worker_branches Status = %+v", wb)
		}
		all, err = reg.StatusAll(t.Context())
		testutil.FailErr(t, "placed StatusAll", err)
		if got := findBucketStatus(t, all, BucketWorkerBranches); got != wb {
			t.Fatalf("placed worker_branches StatusAll = %+v, want %+v", got, wb)
		}
	})

	t.Run("callback_empty_ordinary_and_unavailable", func(t *testing.T) {
		cases := []struct {
			name string
			want WorkerBranches
		}{
			{name: "empty", want: WorkerBranches{Present: false, Bytes: 0, Unavailable: 0}},
			{name: "ordinary", want: WorkerBranches{Present: true, Bytes: 42, Unavailable: 0}},
			{name: "unavailable", want: WorkerBranches{Present: true, Bytes: 19, Unavailable: 3}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				state := t.TempDir()
				reg, err := New(state)
				testutil.FailErr(t, "registry", err)
				reg.SetWorkerBranches(func(context.Context) (WorkerBranches, error) {
					return tc.want, nil
				}, nil)

				wb, err := reg.Status(t.Context(), BucketWorkerBranches)
				testutil.FailErr(t, "callback status", err)
				if !wb.Rebuildable || wb.Present != tc.want.Present || wb.Bytes != tc.want.Bytes || wb.Unavailable != tc.want.Unavailable {
					t.Fatalf("callback Status = %+v, want rebuildable=true %+v", wb, tc.want)
				}
				all, err := reg.StatusAll(t.Context())
				testutil.FailErr(t, "callback StatusAll", err)
				if got := findBucketStatus(t, all, BucketWorkerBranches); got != wb {
					t.Fatalf("callback StatusAll = %+v, want %+v", got, wb)
				}
				if got := findBucketStatus(t, all, BucketSessionScratch); got.Rebuildable {
					t.Fatalf("session_scratch must not be rebuildable: %+v", got)
				}
			})
		}
	})
}

func TestStoreResetPurgesReachablePlacementsAndKeepsAbsentRecords(t *testing.T) {
	state := t.TempDir()
	folder := registerPlacements(t, state)
	testutil.FailErr(t, "reset", ResetStoreCoupled(t.Context(), filepath.Join(state, storeFileName)))
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatalf("reset left the reachable folder: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(state, enginepaths.WorkerPlacementsFileName))
	testutil.FailErr(t, "read registry", err)
	var kept struct {
		Folders []struct {
			ID string `json:"id"`
		} `json:"folders"`
	}
	testutil.FailErr(t, "decode registry", json.Unmarshal(raw, &kept))
	if len(kept.Folders) != 1 || kept.Folders[0].ID != "gone" {
		t.Fatalf("registry after reset = %s", raw)
	}
}
