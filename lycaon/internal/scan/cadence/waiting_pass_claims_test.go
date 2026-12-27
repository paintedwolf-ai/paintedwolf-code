package cadence

import (
	"testing"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func occupyRootScanner(t *testing.T, store *scanbase.SQLStore, canonical, scannerID string) {
	t.Helper()
	busy := authorityScan("busy-"+scannerID, "busy-"+scannerID, canonical, "busy-snapshot", scannerID, api.ScanTargetPaths, nil)
	busy.Trigger = api.ScanTriggerWriteBurst
	testutil.FailErr(t, "occupy "+scannerID, store.Runs.Insert(t.Context(), busy, []string{"main.go"}, ""))
}

func TestWaitingPassesOverTwoFoldersKeepClaimsInBothOrdersAndAcrossRestart(t *testing.T) {
	cases := []struct {
		name           string
		secondDirName  string
		secondScanners []string
		busyPrimary    bool
		first          []string
		second         []string
		expectJoin     bool
	}{
		{
			name:        "primary busy narrower then wider",
			busyPrimary: true,
			first:       []string{"lycaon-sast"},
			second:      []string{"lycaon-sast", "lycaon-secrets"},
		},
		{
			name:        "secondary busy narrower then wider",
			busyPrimary: false,
			first:       []string{"lycaon-sast"},
			second:      []string{"lycaon-sast", "lycaon-secrets"},
		},
		{
			name:           "secondary folder with json-escaped name keeps both passes",
			secondDirName:  `R&D "x"`,
			secondScanners: []string{"lycaon-sast", "lycaon-secrets"},
			busyPrimary:    false,
			first:          []string{"lycaon-sast", "lycaon-secrets"},
			second:         nil,
		},
		{
			name:        "primary busy overlapping passes in reverse order",
			busyPrimary: true,
			first:       []string{"lycaon-sast", "lycaon-sca"},
			second:      []string{"lycaon-sast", "lycaon-secrets"},
		},
		{
			name:        "primary busy wider then narrower joins",
			busyPrimary: true,
			first:       []string{"lycaon-sast", "lycaon-secrets"},
			second:      []string{"lycaon-sast"},
			expectJoin:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newTwoFolderFixtureWithSecondName(t, tc.secondDirName)
			secondScanners := tc.secondScanners
			if len(secondScanners) == 0 {
				secondScanners = []string{"lycaon-sca", "lycaon-sast", "lycaon-secrets"}
			}
			f.registry.byPath = map[string][]string{
				f.pathA: {"lycaon-sca", "lycaon-sast", "lycaon-secrets"},
				f.pathB: secondScanners,
			}
			busyPath := f.pathA
			if !tc.busyPrimary {
				busyPath = f.pathB
			}
			occupyRootScanner(t, f.store, busyPath, "lycaon-sast")

			bindA := scanbase.FullScanContext{
				SessionID:           "sess-a",
				WorkflowRunID:       "wf-a",
				ProjectID:           "proj-two",
				AdditionalRootPaths: []string{f.dirB},
			}
			bindB := scanbase.FullScanContext{
				SessionID:           "sess-a",
				WorkflowRunID:       "wf-b",
				ProjectID:           "proj-two",
				AdditionalRootPaths: []string{f.dirB},
				Categories:          []api.ScanCategory{api.ScanCategorySecurity},
			}

			first, err := f.svc.RequestFull(t.Context(), f.dirA, tc.first, api.ScanTriggerPhaseEnter, bindA)
			testutil.FailErr(t, "RequestFull first", err)
			second, err := f.svc.RequestFull(t.Context(), f.dirA, tc.second, api.ScanTriggerPhaseEnter, bindB)
			testutil.FailErr(t, "RequestFull second", err)
			if tc.expectJoin {
				if second.ID != first.ID {
					t.Fatalf("narrower pass = %s, want joined %s", second.ID, first.ID)
				}
			} else if second.ID == first.ID {
				t.Fatalf("wider/disjoint pass reused %s", first.ID)
			}

			passIDs := []string{first.ID}
			if second.ID != first.ID {
				passIDs = append(passIDs, second.ID)
			}

			// Neither waiting pass may lose its claim or settle early before restart.
			for _, id := range passIDs {
				p, err := f.store.FullPasses.FullPass(t.Context(), id)
				testutil.FailErr(t, "read waiting pass "+id, err)
				for _, m := range p.Members {
					if m.CanonicalPath == busyPath && m.Phase == api.FullPassMemberNotStarted {
						t.Fatalf("pass %s lost claim on %s/%s: %+v", id, m.CanonicalPath, m.ScannerID, p.Members)
					}
				}
				rec, err := f.store.FullPasses.PassRecord(t.Context(), id)
				testutil.FailErr(t, "PassRecord waiting "+id, err)
				if rec.State != scanbase.PassStateRunning {
					t.Fatalf("waiting pass %s state = %s, want running", id, rec.State)
				}
			}
			owed, err := f.store.FullPasses.FullPassOwedForSession(t.Context(), "sess-a")
			testutil.FailErr(t, "FullPassOwedForSession", err)
			if !owed {
				t.Fatalf("FullPassOwedForSession = false while passes wait")
			}

			// Restart while both passes wait on the busy scanner.
			f.restart(t)
			for range 12 {
				completeCadenceScans(t, f.svc, f.store)
				f.svc.Tick(t.Context())
			}

			for _, id := range passIDs {
				p, err := f.store.FullPasses.FullPass(t.Context(), id)
				testutil.FailErr(t, "read finished pass "+id, err)
				if !p.Finished() {
					t.Fatalf("pass %s did not finish: %+v", id, p.Members)
				}
				snapByPath := map[string]string{}
				for _, m := range p.Members {
					if m.Phase != api.FullPassMemberStarted || m.Scan == nil || m.Scan.Status != api.CodeScanStatusComplete {
						t.Fatalf("pass %s member %s/%s = %s (%v), want started+complete", id, m.CanonicalPath, m.ScannerID, m.Phase, m.Scan)
					}
					if prev, ok := snapByPath[m.CanonicalPath]; ok && prev != m.Scan.SourceSnapshotID {
						t.Fatalf("pass %s read two generations on %s: %s vs %s", id, m.CanonicalPath, prev, m.Scan.SourceSnapshotID)
					}
					snapByPath[m.CanonicalPath] = m.Scan.SourceSnapshotID
				}
				rec, err := f.store.FullPasses.PassRecord(t.Context(), id)
				testutil.FailErr(t, "PassRecord finished "+id, err)
				if rec.State != scanbase.PassStateSettled || !rec.Complete {
					t.Fatalf("pass %s record = state=%s complete=%v, want settled+complete", id, rec.State, rec.Complete)
				}
			}

			for _, runID := range []string{"wf-a", "wf-b"} {
				st := f.gateStatus(t, runID, "sess-a", "complete")
				if st.Status != api.ObligationStatusComplete {
					t.Fatalf("workflow %s gate = %s (%s), want complete", runID, st.Status, st.Error)
				}
			}
		})
	}
}
