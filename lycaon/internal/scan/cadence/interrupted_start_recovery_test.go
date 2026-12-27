package cadence

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInterruptedStartRecoversAcrossEveryStepFolderAndMode(t *testing.T) {
	type breakStep string
	const (
		stepSnapshotBound             breakStep = "snapshot_bound"
		stepMarkedStarted             breakStep = "marked_started"
		stepFirstEnqueued             breakStep = "first_enqueued"
		stepBoundBeforeFinishDispatch breakStep = "bound_before_finish_dispatch"
	)
	type interruptMode string
	const (
		modeCancel         interruptMode = "cancel"
		modeExpiredRestart interruptMode = "expired_claim_restart"
	)

	steps := []breakStep{stepSnapshotBound, stepMarkedStarted, stepFirstEnqueued, stepBoundBeforeFinishDispatch}
	folders := []struct {
		name      string
		secondary bool
	}{
		{name: "first_folder", secondary: false},
		{name: "second_folder", secondary: true},
	}
	modes := []interruptMode{modeCancel, modeExpiredRestart}

	for _, step := range steps {
		for _, folder := range folders {
			for _, mode := range modes {
				name := string(step) + "/" + folder.name + "/" + string(mode)
				t.Run(name, func(t *testing.T) {
					f := newTwoFolderFixture(t)
					f.registry.byPath = map[string][]string{
						f.pathA: {"lycaon-sca", "lycaon-sast", "lycaon-secrets"},
						f.pathB: {"lycaon-sca", "lycaon-sast", "lycaon-secrets"},
					}
					targetPath := f.pathA
					targetDir := f.dirA
					if folder.secondary {
						targetPath = f.pathB
						targetDir = f.dirB
					}

					// Occupy one scanner on targetPath so RequestFull admits Pass 1 without
					// dispatching it immediately, then release that scan so our manual claim
					// can break off at each exact step of the start.
					occupyRootScanner(t, f.store, targetPath, "lycaon-sast")
					bind1 := scanbase.FullScanContext{
						SessionID:           "sess-a",
						WorkflowRunID:       "wf-a",
						ProjectID:           "proj-two",
						AdditionalRootPaths: []string{f.dirB},
					}
					pass1, err := f.svc.RequestFull(t.Context(), f.dirA, []string{"lycaon-sast", "lycaon-secrets"}, api.ScanTriggerPhaseEnter, bind1)
					testutil.FailErr(t, "RequestFull pass1", err)

					expectedPasses := []string{pass1.ID}
					expectedRuns := []string{"wf-a"}
					if step != stepBoundBeforeFinishDispatch {
						// Queue a younger pass behind pass1 so we prove pass1's put-back claim
						// still runs first and the scanner picks up the next work afterward.
						bind2 := scanbase.FullScanContext{
							SessionID:           "sess-a",
							WorkflowRunID:       "wf-b",
							ProjectID:           "proj-two",
							AdditionalRootPaths: []string{f.dirB},
						}
						pass2, err := f.svc.RequestFull(t.Context(), f.dirA, []string{"lycaon-sca", "lycaon-sast", "lycaon-secrets"}, api.ScanTriggerPhaseEnter, bind2)
						testutil.FailErr(t, "RequestFull pass2", err)
						if pass2.ID == pass1.ID {
							t.Fatalf("pass2 unexpectedly joined pass1 before start")
						}
						expectedPasses = append(expectedPasses, pass2.ID)
						expectedRuns = append(expectedRuns, "wf-b")
					}

					// Clear the synthetic busy scan so both scanners on targetPath are free to claim pass1.
					_, err = f.database.ExecContext(t.Context(), `UPDATE code_scans SET status = 'complete', completed_at = '2026-01-01T00:00:01Z' WHERE id = 'busy-lycaon-sast'`)
					testutil.FailErr(t, "complete busy scan", err)

					claims := claimBook{c: f.svc}
					claimed, err := claims.claimDueSeries(t.Context(), targetPath)
					testutil.FailErr(t, "claimDueSeries pass1", err)
					if len(claimed) != 2 {
						t.Fatalf("claimed = %d rows, want 2 for %s", len(claimed), targetPath)
					}

					dispatcher := rootDispatcher{c: f.svc}
					snapshot, headSHA, err := dispatcher.publishGeneration(t.Context(), targetPath, claimed)
					testutil.FailErr(t, "publishGeneration", err)
					executions, _ := dispatcher.dispatchExecutions(t.Context(), targetPath, claimed)
					selections, err := dispatcher.dispatchTargetSelections(t.Context(), claimed, snapshot, executions)
					testutil.FailErr(t, "dispatchTargetSelections", err)
					gen := dispatchGeneration{
						canonical: targetPath, snapshot: snapshot, headSHA: headSHA,
						executions: executions, selections: selections,
					}
					cohorts := dispatchCohorts(claimed)
					if len(cohorts) != 1 || cohorts[0].passID != pass1.ID {
						t.Fatalf("cohorts = %+v, want single cohort for pass1 %s", cohorts, pass1.ID)
					}

					// Step 1: bind snapshot (EnsureAssessment / BindPassRootSnapshot).
					assessment, err := dispatcher.ensureCohortAssessment(t.Context(), gen, cohorts[0])
					testutil.FailErr(t, "ensureCohortAssessment", err)

					// Step 2: mark full pass started.
					if step == stepMarkedStarted || step == stepFirstEnqueued || step == stepBoundBeforeFinishDispatch {
						testutil.FailErr(t, "MarkFullPassStarted", f.store.FullPasses.MarkFullPassStarted(t.Context(), pass1.ID, f.clock.Now()))
					}

					// Step 3: enqueue only the first of the two scanners.
					if step == stepFirstEnqueued {
						firstRow := cohorts[0].rows[0]
						execution := gen.executions[firstRow.ScannerID]
						selection := gen.selections[firstRow.ScannerID].target
						record, err := f.svc.Coordinator.Enqueue(t.Context(), scanbase.EnqueueRequest{
							ProjectDir: targetPath, Categories: firstRow.Categories, ScannerID: firstRow.ScannerID,
							Paths: selection.Paths, DeletedPaths: selection.DeletedPaths, TargetKind: selection.Kind,
							HeadSHA: gen.headSHA, SourceSnapshotID: gen.snapshot.ID, Trigger: assessment.trigger,
							AssessmentID: assessment.id, RequiredScanners: assessment.required,
							ExecutionManifest: &execution.Manifest, ExecutionFingerprint: execution.Fingerprint,
							BaseSnapshotID: selection.BaseSnapshotID, Assessment: assessment.draft,
							MultiRootPass: assessment.multiRootSecondary,
						})
						testutil.FailErr(t, "enqueue first scanner", err)
						testutil.FailErr(t, "finishDispatch first scanner", claims.finishDispatch(t.Context(), firstRow, record))
						testutil.FailErr(t, "BindFullPassScan first scanner", f.store.FullPasses.BindFullPassScan(t.Context(), pass1.ID, record.ID))
					}

					// Step 4: store and bind both scanners' scans, never calling finishDispatch.
					if step == stepBoundBeforeFinishDispatch {
						for _, row := range cohorts[0].rows {
							execution := gen.executions[row.ScannerID]
							selection := gen.selections[row.ScannerID].target
							record, err := f.svc.Coordinator.Enqueue(t.Context(), scanbase.EnqueueRequest{
								ProjectDir: targetPath, Categories: row.Categories, ScannerID: row.ScannerID,
								Paths: selection.Paths, DeletedPaths: selection.DeletedPaths, TargetKind: selection.Kind,
								HeadSHA: gen.headSHA, SourceSnapshotID: gen.snapshot.ID, Trigger: assessment.trigger,
								AssessmentID: assessment.id, RequiredScanners: assessment.required,
								ExecutionManifest: &execution.Manifest, ExecutionFingerprint: execution.Fingerprint,
								BaseSnapshotID: selection.BaseSnapshotID, Assessment: assessment.draft,
								MultiRootPass: assessment.multiRootSecondary,
							})
							testutil.FailErr(t, "enqueue "+row.ScannerID, err)
							testutil.FailErr(t, "BindFullPassScan "+row.ScannerID, f.store.FullPasses.BindFullPassScan(t.Context(), pass1.ID, record.ID))
						}
					}

					// Break off now by either cancel or expired claim after restart.
					switch mode {
					case modeCancel:
						claims.cleanupDispatches(t.Context(), claimed)
						// Advance past requeue backoff so the put-back claim is due.
						f.clock.Advance(2 * time.Minute)
					case modeExpiredRestart:
						f.clock.Advance(scanbase.DispatchClaimTTL + time.Second)
						f.restart(t)
					}

					// Complete all work via normal cadence ticks.
					for range 16 {
						completeCadenceScans(t, f.svc, f.store)
						f.svc.Tick(t.Context())
					}

					for _, id := range expectedPasses {
						p, err := f.store.FullPasses.FullPass(t.Context(), id)
						testutil.FailErr(t, "read pass "+id, err)
						if !p.Finished() {
							t.Fatalf("pass %s did not finish after %s: %+v", id, name, p.Members)
						}
						for _, m := range p.Members {
							if m.Phase != api.FullPassMemberStarted || m.Scan == nil || m.Scan.Status != api.CodeScanStatusComplete {
								t.Fatalf("pass %s member %s/%s = %s (%v), want started+complete", id, m.CanonicalPath, m.ScannerID, m.Phase, m.Scan)
							}
						}
						rec, err := f.store.FullPasses.PassRecord(t.Context(), id)
						testutil.FailErr(t, "PassRecord "+id, err)
						if rec.State != scanbase.PassStateSettled || !rec.Complete {
							t.Fatalf("pass %s record = state=%s complete=%v, want settled+complete", id, rec.State, rec.Complete)
						}
					}

					for _, runID := range expectedRuns {
						st := f.gateStatus(t, runID, "sess-a", "complete")
						if st.Status != api.ObligationStatusComplete {
							t.Fatalf("workflow %s gate = %s (%s), want complete", runID, st.Status, st.Error)
						}
					}

					// No row may remain due without work after all passes settle.
					for _, p := range []string{f.pathA, f.pathB} {
						rows, err := f.store.Series.ListSeriesForPath(t.Context(), p)
						testutil.FailErr(t, "ListSeriesForPath "+p, err)
						for _, row := range rows {
							if !row.DueAt.IsZero() || row.DesiredPassID != "" || row.DispatchToken != "" {
								t.Fatalf("series %s/%s still due or holding pass after settle: due=%v desired_pass=%q token=%q",
									p, row.ScannerID, row.DueAt, row.DesiredPassID, row.DispatchToken)
							}
						}
					}

					// A subsequent file edit must get its automatic delta scan.
					scansBefore, err := f.store.Reads.ListByCanonicalPath(t.Context(), targetPath)
					testutil.FailErr(t, "ListByCanonicalPath before edit", err)
					testutil.FailErr(t, "edit main.go", os.WriteFile(filepath.Join(targetDir, "main.go"), []byte("package main\nfunc editedAfterRecovery() {}\n"), 0o600))
					testutil.FailErr(t, "NoteWrites after recovery", f.svc.NoteWrites(t.Context(), targetDir, []string{"main.go"}))
					f.clock.Advance(2 * time.Minute)
					f.svc.Tick(t.Context())
					scansAfter, err := f.store.Reads.ListByCanonicalPath(t.Context(), targetPath)
					testutil.FailErr(t, "ListByCanonicalPath after edit", err)
					if len(scansAfter) <= len(scansBefore) {
						t.Fatalf("changed file did not trigger automatic scan on %s: before=%d after=%d", targetPath, len(scansBefore), len(scansAfter))
					}
				})
			}
		}
	}
}

func TestCorruptStoredPassTargetsReleaseHungSeriesRows(t *testing.T) {
	cases := []struct {
		name      string
		rootsJSON func(canonical string) string
	}{
		{
			name:      "non_array_json",
			rootsJSON: func(string) string { return `{"corrupt":true}` },
		},
		{
			name: "empty_root_id",
			rootsJSON: func(canonical string) string {
				return `[{"root_id":"","canonical_path":` + `"` + canonical + `"` + `}]`
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newTwoFolderFixture(t)
			f.registry.byPath = map[string][]string{
				f.pathA: {"lycaon-sast"},
				f.pathB: {"lycaon-sast"},
			}
			occupyRootScanner(t, f.store, f.pathA, "lycaon-sast")

			bind1 := scanbase.FullScanContext{
				SessionID:           "sess-a",
				WorkflowRunID:       "wf-a",
				ProjectID:           "proj-two",
				AdditionalRootPaths: []string{f.dirB},
			}
			corruptPass, err := f.svc.RequestFull(t.Context(), f.dirA, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, bind1)
			testutil.FailErr(t, "RequestFull corruptPass", err)

			// Corrupt stored targets with valid JSON that cannot be decoded as required roots.
			_, err = f.database.ExecContext(t.Context(), `UPDATE security_full_passes SET required_roots_json = ? WHERE id = ?`, tc.rootsJSON(f.pathA), corruptPass.ID)
			testutil.FailErr(t, "corrupt required_roots_json", err)

			owed, err := f.store.FullPasses.OwedPassesForPath(t.Context(), f.pathA)
			testutil.FailErr(t, "OwedPassesForPath", err)
			foundCorrupt := false
			for _, p := range owed {
				if p.ID == corruptPass.ID && p.CorruptErr != nil {
					foundCorrupt = true
				}
			}
			if !foundCorrupt {
				t.Fatalf("OwedPassesForPath did not surface corrupt pass %s: %+v", corruptPass.ID, owed)
			}

			// Queue fresh delta work behind the corrupt pass and free the busy scanner.
			_, err = f.database.ExecContext(t.Context(), `UPDATE code_scans SET status = 'complete', completed_at = '2026-01-01T00:00:01Z' WHERE id = 'busy-lycaon-sast'`)
			testutil.FailErr(t, "complete busy scan", err)
			testutil.FailErr(t, "NoteWrites", f.svc.NoteWrites(t.Context(), f.dirA, []string{"main.go"}))
			f.clock.Advance(2 * time.Minute)

			// Normal cadence tick must release the series row from the corrupt pass and run the delta scan.
			f.svc.Tick(t.Context())
			row, err := f.store.Series.GetSeries(t.Context(), f.pathA, "lycaon-sast")
			testutil.FailErr(t, "GetSeries", err)
			if row == nil || row.DesiredPassID == corruptPass.ID {
				t.Fatalf("series still stuck on corrupt pass %s: %+v", corruptPass.ID, row)
			}
			if row.ActiveScanID == "" {
				t.Fatalf("series did not advance to next work after releasing corrupt pass: %+v", row)
			}
		})
	}
}
