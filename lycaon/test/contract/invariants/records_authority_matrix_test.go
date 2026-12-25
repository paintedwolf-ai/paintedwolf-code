package invariants_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// topologyCase models one principal-to-row relationship in the W1 matrix.
// The matrix covers every form, execution context and session mode.
var (
	writeForms = []recordrelations.WriteFormKind{
		recordrelations.WriteFormInsert, recordrelations.WriteFormInsertSelect,
		recordrelations.WriteFormUpdate, recordrelations.WriteFormDelete,
	}
	writeContexts = []recordrelations.WriteContext{
		recordrelations.WriteContextForegroundSQLite, recordrelations.WriteContextForegroundPython,
		recordrelations.WriteContextBackgroundJob, recordrelations.WriteContextSavedView,
		recordrelations.WriteContextWait, recordrelations.WriteContextSubscribe, recordrelations.WriteContextTrigger,
	}
	writeModes = []recordrelations.WriteMode{recordrelations.WriteModeNormal, recordrelations.WriteModeAsk}
)

type topologyCase struct {
	name      string
	topology  recordrelations.Topology
	targetRow map[string]any
	// Independent oracle ownership facts (never derived from AuthorizeWrite).
	isOwnWorkerLeg          bool
	isOwnJob                bool
	isOwnCoordinatorWorker  bool
	isOwnCoordinatorSession bool
	isOwnSelfSession        bool
}

func matrixTopologyCases() []topologyCase {
	return []topologyCase{
		{
			name: "own_leg",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				LegID:         "leg-1",
				JobID:         "job-1",
				SandboxID:     "sb-shared",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w1",
				"worker_id":  "w1",
				"leg_id":     "leg-1",
				"task_id":    "job-1",
			},
			isOwnWorkerLeg:   true,
			isOwnJob:         true,
			isOwnSelfSession: true,
		},
		{
			name: "earlier_round",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				LegID:         "leg-1",
				JobID:         "job-1",
				SandboxID:     "sb-1",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w1",
				"worker_id":  "w1",
				"leg_id":     "leg-1",
				"task_id":    "job-0",
			},
			isOwnWorkerLeg:   true,
			isOwnSelfSession: true,
		},
		{
			name: "own_worker_without_leg",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w1",
				"worker_id":  "w1",
			},
			isOwnWorkerLeg:   true,
			isOwnSelfSession: true,
		},
		{
			name: "own_worker_null_leg",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w1",
				"worker_id":  "w1",
				"leg_id":     nil,
			},
			isOwnWorkerLeg:   true,
			isOwnSelfSession: true,
		},
		{
			name: "own_worker_other_leg",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				LegID:         "leg-1",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w1",
				"worker_id":  "w1",
				"leg_id":     "leg-2",
			},
		},
		{
			name: "own_worker_unplanned_row_with_leg",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w1",
				"worker_id":  "w1",
				"leg_id":     "leg-1",
			},
		},
		{
			name: "peer_leg",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				LegID:         "leg-1",
				JobID:         "job-1",
				SandboxID:     "sb-1",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w2",
				"worker_id":  "w2",
				"leg_id":     "leg-2",
				"task_id":    "job-2",
			},
		},
		{
			name: "swapped_sibling",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				LegID:         "leg-1",
				JobID:         "job-1",
				SandboxID:     "sb-1",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w2",
				"worker_id":  "w1",
				"leg_id":     "leg-2",
				"task_id":    "job-2",
			},
		},
		{
			name: "own_worker",
			topology: recordrelations.Topology{
				SessionID:           "sess-coord-1",
				RootSessionID:       "sess-coord-1",
				SandboxID:           "sb-coord-1",
				IsWorker:            false,
				ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
			},
			targetRow: map[string]any{
				"session_id": "sess-w1",
				"worker_id":  "w1",
				"task_id":    "job-1",
			},
			isOwnCoordinatorWorker: true,
		},
		{
			name: "other_coordinator_worker",
			topology: recordrelations.Topology{
				SessionID:           "sess-coord-1",
				RootSessionID:       "sess-coord-1",
				SandboxID:           "sb-coord-1",
				IsWorker:            false,
				ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
			},
			targetRow: map[string]any{
				"session_id": "sess-w-other",
				"worker_id":  "w-other",
			},
		},
		{
			name: "parent_session",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				LegID:         "leg-1",
				JobID:         "job-1",
				SandboxID:     "sb-1",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-coord-1",
			},
		},
		{
			name: "other_session",
			topology: recordrelations.Topology{
				SessionID:     "sess-coord-1",
				RootSessionID: "sess-coord-1",
				SandboxID:     "sb-coord-1",
				IsWorker:      false,
			},
			targetRow: map[string]any{
				"session_id": "sess-unrelated",
			},
		},
		{
			name: "two_principals_one_runner",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				LegID:         "leg-1",
				JobID:         "job-1",
				SandboxID:     "sb-shared",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w2",
				"worker_id":  "w2",
				"leg_id":     "leg-2",
				"task_id":    "job-2",
				"sandbox_id": "sb-shared",
			},
		},
		{
			name: "own_coordinator_session",
			topology: recordrelations.Topology{
				SessionID:     "sess-coord-1",
				RootSessionID: "sess-coord-1",
				SandboxID:     "sb-coord-1",
				IsWorker:      false,
			},
			targetRow: map[string]any{
				"session_id": "sess-coord-1",
			},
			isOwnCoordinatorSession: true,
			isOwnSelfSession:        true,
		},
	}
}

// independentWriteOracle computes the expected admission outcome purely from
// profile effective kinds, operation restrictions, resolved deny rules,
// topology ownership facts, and the compiled relation catalog — never calling
// Reach.AuthorizeWrite.
func independentWriteOracle(
	readKinds, deniedKinds map[recordrelations.Kind]bool,
	granted func(recordrelations.WriteOperation) bool,
	rel recordrelations.Relation,
	tc topologyCase,
	form recordrelations.WriteFormKind,
	cols []string,
	wctx recordrelations.WriteContext,
	mode recordrelations.WriteMode,
) (bool, recordrelations.WriteRefusalReason, *recordrelations.WriteOperation) {
	if wctx != recordrelations.WriteContextForegroundSQLite && wctx != recordrelations.WriteContextForegroundPython {
		return false, recordrelations.ReasonContextNotAllowed, nil
	}
	admits := func(op recordrelations.WriteOperation) bool {
		return mode == recordrelations.WriteModeNormal || op.Ask != recordrelations.AskNone
	}
	if mode != recordrelations.WriteModeNormal && (rel.Write == nil || !slices.ContainsFunc(rel.Write.Operations, admits)) {
		return false, recordrelations.ReasonReadOnlyMode, nil
	}
	if rel.Write == nil {
		return false, recordrelations.ReasonReadOnlyRelation, nil
	}
	for _, c := range cols {
		if rel.Write.IsHostColumn(c) {
			return false, recordrelations.ReasonHostOwnedColumn, nil
		}
	}

	var matchedOp *recordrelations.WriteOperation
	for i := range rel.Write.Operations {
		op := &rel.Write.Operations[i]
		for _, f := range op.Forms {
			if f.Kind != form {
				continue
			}
			if form != recordrelations.WriteFormUpdate {
				matchedOp = op
				break
			}
			if len(cols) > 0 {
				ok := true
				for _, c := range cols {
					if !slices.Contains(f.Columns, c) {
						ok = false
						break
					}
				}
				if ok {
					matchedOp = op
					break
				}
			}
		}
		if matchedOp != nil {
			break
		}
	}
	if matchedOp == nil {
		immutable := slices.ContainsFunc(rel.Write.Operations, func(op recordrelations.WriteOperation) bool {
			return op.ImmutableRows || slices.ContainsFunc(op.Forms, func(f recordrelations.WriteFormSpec) bool { return f.Kind == recordrelations.WriteFormUpdate })
		})
		permanent := slices.ContainsFunc(rel.Write.Operations, func(op recordrelations.WriteOperation) bool { return op.PermanentRows })
		switch {
		case form == recordrelations.WriteFormUpdate && immutable:
			return false, recordrelations.ReasonCheckImmutable, nil
		case permanent && (form == recordrelations.WriteFormUpdate || form == recordrelations.WriteFormDelete):
			return false, recordrelations.ReasonRowsArePermanent, nil
		default:
			return false, recordrelations.ReasonFormNotAllowed, nil
		}
	}

	if !admits(*matchedOp) {
		return false, recordrelations.ReasonReadOnlyMode, nil
	}
	if deniedKinds[rel.Kind] {
		if !(rel.Kind == recordrelations.CoordinationKind && tc.topology.IsWorker && !matchedOp.OpensNewRound) {
			return false, recordrelations.ReasonRoleDenied, nil
		}
	}
	if !readKinds[rel.Kind] {
		return false, recordrelations.ReasonWithheldKind, nil
	}
	if !granted(*matchedOp) {
		return false, recordrelations.ReasonOperationDenied, nil
	}

	var matchedOwner *recordrelations.WriteOwnerRule
	for i := range matchedOp.Owner {
		rule := &matchedOp.Owner[i]
		switch rule.Role {
		case recordrelations.OwnerWorkerLeg:
			if tc.topology.IsWorker {
				matchedOwner = rule
			}
		case recordrelations.OwnerCoordinatorWorkers:
			if !tc.topology.IsWorker {
				matchedOwner = rule
			}
		case recordrelations.OwnerCoordinatorSession:
			if !tc.topology.IsWorker {
				matchedOwner = rule
			}
		case recordrelations.OwnerSelfSession:
			matchedOwner = rule
		}
		if matchedOwner != nil {
			break
		}
	}
	if matchedOwner == nil {
		return false, recordrelations.ReasonNotOwnWorker, nil
	}

	for _, c := range cols {
		if slices.Contains(matchedOwner.HostColumns, c) {
			return false, recordrelations.ReasonHostOwnedColumn, nil
		}
		if slices.Contains(matchedOwner.ForbiddenColumns, c) {
			return false, recordrelations.ReasonColumnNotAllowed, nil
		}
		if _, known := rel.Write.Columns[c]; !known {
			return false, recordrelations.ReasonColumnNotAllowed, nil
		}
	}
	if form == recordrelations.WriteFormInsert || form == recordrelations.WriteFormInsertSelect {
		for _, c := range matchedOwner.RequiredColumns {
			if !slices.Contains(cols, c) {
				return false, recordrelations.ReasonColumnNotAllowed, nil
			}
		}
	} else if rel.Write.OwnRows {
		// The relation's reader has shown the actor its own rows only.
		return true, "", matchedOp
	}
	var owns bool
	switch matchedOwner.Role {
	case recordrelations.OwnerWorkerLeg:
		owns = tc.isOwnWorkerLeg
		if rel.Write.JobColumn != "" && (form == recordrelations.WriteFormUpdate || form == recordrelations.WriteFormDelete) {
			owns = tc.isOwnJob
		}
	case recordrelations.OwnerCoordinatorWorkers:
		owns = tc.isOwnCoordinatorWorker
	case recordrelations.OwnerCoordinatorSession:
		owns = tc.isOwnCoordinatorSession
	case recordrelations.OwnerSelfSession:
		owns = tc.isOwnSelfSession
	}
	if !owns {
		return false, recordrelations.ReasonNotOwnWorker, nil
	}
	return true, "", matchedOp
}

// namedOperation gives a statement the value by which its operation is told
// from the others of its form.
func namedOperation(rel recordrelations.Relation, form recordrelations.WriteFormKind, cols []string) map[string]any {
	values := map[string]any{}
	if rel.Write == nil {
		return values
	}
	for _, op := range rel.Write.Operations {
		d := op.Discriminator
		if d == nil || !slices.Contains(cols, d.Column) {
			continue
		}
		if slices.ContainsFunc(op.Forms, func(f recordrelations.WriteFormSpec) bool { return f.Kind == form }) {
			values[d.Column] = d.Values[0]
		}
	}
	return values
}

// TestAuthorityMatrixW1CatalogSweep sweeps every compiled relation from
// recordrelations.All() × every bundled profile + v1.0.2 released overlay
// profile × every topology × every write form × columns × contexts × modes
// (including Ask mode and denied coordination rule) against the independent
// oracle.
func TestAuthorityMatrixW1CatalogSweep(t *testing.T) {
	t.Parallel()

	bundled, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)

	ovRaw, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t),
		"lycaon", "internal", "sandbox", "testdata", "v1.0.2", "overlay_retired_denials.yaml"))
	contractcheck.FailErr(t, "read v1.0.2 overlay fixture", err)
	ov, err := sandbox.ParseRecordsOverlay(ovRaw)
	contractcheck.FailErr(t, "ParseRecordsOverlay", err)
	coordinator := bundled[slices.IndexFunc(bundled, func(p sandbox.ToolProfile) bool { return p.ID == "coordinator" })]
	narrowedProfile, err := sandbox.NarrowProfileRecords(coordinator, ov)
	contractcheck.FailErr(t, "NarrowProfileRecords", err)
	narrowedProfile.ID = coordinator.ID + "_v102_overlay"

	profiles := append(slices.Clone(bundled), narrowedProfile)
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	catalogRelations := recordrelations.All()
	topologies := matrixTopologyCases()

	cells := 0
	for _, prof := range profiles {
		readSet := recordrelations.AllKinds()
		if prof.Records != nil {
			readSet = map[recordrelations.Kind]bool{}
			for _, k := range prof.Records {
				readSet[k] = true
			}
		}
		// What the profile offers as tools decides, read from its lists.
		has := func(list []string, tool string) bool {
			return slices.ContainsFunc(list, func(pattern string) bool {
				ok, err := path.Match(pattern, tool)
				contractcheck.FailErr(t, "tool pattern "+pattern, err)
				return ok
			})
		}
		offered := slices.Collect(maps.Keys(prof.Tools))
		granted := func(op recordrelations.WriteOperation) bool {
			if slices.Contains(prof.DenyRecordWriteOperations, op.ID) {
				return false
			}
			return slices.Contains(prof.RecordWriteOperations, op.ID) || slices.ContainsFunc(op.ReleasedTools, func(tool string) bool {
				return has(offered, tool) && !has(prof.DenyTools, tool)
			})
		}

		for _, tc := range topologies {
			for _, denyCoord := range []bool{false, true} {
				var denied map[recordrelations.Kind]bool
				if denyCoord {
					denied = map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
				}
				reach, ok := boundary.RecordsReach(context.Background(), tc.topology.SessionID, prof.ID, denied, nil, tc.topology)
				if !ok {
					t.Fatalf("RecordsReach returned !ok for profile %q", prof.ID)
				}
				for _, rel := range catalogRelations {
					colSets := [][]string{nil}
					if rel.Write != nil {
						var agentCols, hostCols []string
						for _, col := range rel.Columns {
							if spec, ok := rel.Write.Columns[col]; ok {
								if spec.Authority == recordrelations.ColumnAgent {
									agentCols = append(agentCols, col)
								} else {
									hostCols = append(hostCols, col)
								}
							}
						}
						if len(agentCols) > 0 {
							colSets = append(colSets, agentCols, []string{agentCols[0]})
						}
						for _, hc := range hostCols {
							colSets = append(colSets, []string{hc})
						}
						for _, op := range rel.Write.Operations {
							for _, form := range op.Forms {
								if len(form.Columns) > 0 {
									colSets = append(colSets, form.Columns)
								}
							}
						}
					}
					for _, form := range writeForms {
						for _, cols := range colSets {
							if form == recordrelations.WriteFormDelete && len(cols) > 0 {
								continue
							}
							if form != recordrelations.WriteFormDelete && len(cols) == 0 && rel.Write != nil {
								continue
							}
							for _, wctx := range writeContexts {
								for _, mode := range writeModes {
									if denyCoord && (mode != recordrelations.WriteModeNormal || !wctx.AdmitsWrite()) {
										continue
									}
									cells++
									wantOK, wantReason, wantOp := independentWriteOracle(readSet, denied, granted, rel, tc, form, cols, wctx, mode)
									got := reach.AuthorizeWrite(rel, recordrelations.WriteAttempt{
										Form:      form,
										Columns:   cols,
										Values:    namedOperation(rel, form, cols),
										TargetRow: tc.targetRow,
										Context:   wctx,
										Mode:      mode,
									})
									if got.Allowed != wantOK {
										t.Fatalf("W1 mismatch: prof=%s rel=%s topo=%s form=%s cols=%v ctx=%s mode=%s denyCoord=%t: got allowed=%t (%v), want allowed=%t (%s)",
											prof.ID, rel.Name, tc.name, form, cols, wctx, mode, denyCoord, got.Allowed, got.Refusal, wantOK, wantReason)
									}
									if !wantOK {
										if got.Refusal == nil || got.Reason != wantReason {
											t.Fatalf("W1 refusal mismatch: prof=%s rel=%s topo=%s form=%s cols=%v ctx=%s mode=%s: got %v, want reason %s",
												prof.ID, rel.Name, tc.name, form, cols, wctx, mode, got.Refusal, wantReason)
										}
										var hostOwned *recordrelations.HostOwnedError
										if errors.As(got.Refusal, &hostOwned) != (wantReason == recordrelations.ReasonHostOwnedColumn) {
											t.Fatalf("W1 refusal %v has the wrong type for %s", got.Refusal, wantReason)
										}
									} else if wantOp != nil && (got.OperationID != wantOp.ID || got.Settles != wantOp.Settles || got.Service != wantOp.Service || got.Effect != wantOp.Effect) {
										t.Fatalf("W1 decision metadata mismatch on %s: got (%s, %s, %s, %s), want (%s, %s, %s, %s)",
											rel.Name, got.OperationID, got.Settles, got.Service, got.Effect, wantOp.ID, wantOp.Settles, wantOp.Service, wantOp.Effect)
									}
								}
							}
						}
					}
				}
			}
		}
	}
	if cells < 5000 {
		t.Fatalf("expected broad catalog matrix sweep, only evaluated %d cells", cells)
	}
}

// TestAuthorityMatrixW1RowsAreDecidedOneByOne verifies on the compiled
// shared_findings declaration that a host column, the call's context and the
// session's mode each refuse a row, and that a running worker keeps its writes
// under a coordination deny.
func TestAuthorityMatrixW1RowsAreDecidedOneByOne(t *testing.T) {
	t.Parallel()

	rel, ok := recordrelations.Lookup(string(recordrelations.SharedFindings))
	if !ok || rel.Write == nil {
		t.Fatal("shared_findings must be declared writable in recordrelations catalog")
	}

	inFlightWorker := recordrelations.Reach{
		Kinds:           recordrelations.AllKinds(),
		WriteOperations: map[string]bool{"shared_findings.insert": true},
		DeniedKinds:     map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
		Topology: recordrelations.Topology{
			SessionID:     "sess-w1",
			RootSessionID: "sess-root-1",
			WorkerID:      "w1",
			LegID:         "leg-1",
			IsWorker:      true,
		},
	}

	row := recordrelations.WriteAttempt{
		Form:    recordrelations.WriteFormInsert,
		Columns: []string{"summary", "body", "ref"},
		Values:  map[string]any{"summary": "s", "body": "b", "ref": "lycaon/internal/foo.go:10"},
		Context: recordrelations.WriteContextForegroundSQLite,
		Mode:    recordrelations.WriteModeNormal,
	}
	if got := inFlightWorker.AuthorizeWrite(rel, row); got.OperationID != "shared_findings.insert" || got.Effect != recordrelations.EffectHostState {
		t.Fatalf("admitted = %+v, want shared_findings.insert / host_state", got)
	}
	for want, change := range map[recordrelations.WriteRefusalReason]func(*recordrelations.WriteAttempt){
		recordrelations.ReasonHostOwnedColumn:   func(a *recordrelations.WriteAttempt) { a.Columns = append([]string{"finding_id"}, a.Columns...) },
		recordrelations.ReasonContextNotAllowed: func(a *recordrelations.WriteAttempt) { a.Context = recordrelations.WriteContextBackgroundJob },
		recordrelations.ReasonReadOnlyMode:      func(a *recordrelations.WriteAttempt) { a.Mode = "" },
		recordrelations.ReasonConflictClause:    func(a *recordrelations.WriteAttempt) { a.HasConflictClause = true },
	} {
		bad := row
		change(&bad)
		if got := inFlightWorker.AuthorizeWrite(rel, bad); got.Allowed || got.Reason != want {
			t.Errorf("%s: %+v", want, got)
		}
	}
	ask := row
	ask.Mode = recordrelations.WriteModeAsk
	if got := inFlightWorker.AuthorizeWrite(rel, ask); got.Reason != recordrelations.ReasonReadOnlyMode {
		t.Errorf("ask mode: %+v", got)
	}
}
