package invariants_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// topologyCase models one principal-to-row relationship in the W1 matrix.
type topologyCase struct {
	name      string
	topology  recordrelations.Topology
	targetRow map[string]any
	// Independent oracle ownership facts (never derived from AuthorizeWrite).
	isOwnWorkerLeg          bool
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
				SandboxID:     "sb-shared",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w1",
				"worker_id":  "w1",
				"leg_id":     "leg-1",
			},
			isOwnWorkerLeg:   true,
			isOwnSelfSession: true,
		},
		{
			name: "peer_leg",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				LegID:         "leg-1",
				SandboxID:     "sb-1",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w2",
				"worker_id":  "w2",
				"leg_id":     "leg-2",
			},
		},
		{
			name: "swapped_sibling",
			topology: recordrelations.Topology{
				SessionID:     "sess-w1",
				RootSessionID: "sess-coord-1",
				WorkerID:      "w1",
				LegID:         "leg-1",
				SandboxID:     "sb-1",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w2",
				"worker_id":  "w1",
				"leg_id":     "leg-2",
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
				SandboxID:     "sb-shared",
				IsWorker:      true,
			},
			targetRow: map[string]any{
				"session_id": "sess-w2",
				"worker_id":  "w2",
				"leg_id":     "leg-2",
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
	readKinds, writeKinds, deniedKinds map[recordrelations.Kind]bool,
	allowedOps, deniedOps map[string]bool,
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
	if mode != recordrelations.WriteModeNormal {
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
		return false, recordrelations.ReasonFormNotAllowed, nil
	}

	if deniedKinds[rel.Kind] {
		if !(rel.Kind == recordrelations.CoordinationKind && tc.topology.IsWorker && !matchedOp.OpensNewRound) {
			return false, recordrelations.ReasonRoleDenied, nil
		}
	}
	if !readKinds[rel.Kind] || !writeKinds[rel.Kind] {
		return false, recordrelations.ReasonWithheldKind, nil
	}
	if deniedOps[matchedOp.ID] || (allowedOps != nil && !allowedOps[matchedOp.ID]) {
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
	var owns bool
	switch matchedOwner.Role {
	case recordrelations.OwnerWorkerLeg:
		owns = tc.isOwnWorkerLeg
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
	narrowedProfile, err := sandbox.NarrowProfileRecords(bundled[0], ov)
	contractcheck.FailErr(t, "NarrowProfileRecords", err)
	narrowedProfile.ID = bundled[0].ID + "_v102_overlay"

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
		writeSet := map[recordrelations.Kind]bool{}
		for _, k := range prof.RecordWrites {
			if readSet[k] {
				writeSet[k] = true
			}
		}
		var allowedOps map[string]bool
		if prof.RecordWriteOperations != nil {
			allowedOps = map[string]bool{}
			for _, op := range prof.RecordWriteOperations {
				allowedOps[op] = true
			}
		}
		var deniedOps map[string]bool
		if len(prof.DenyRecordWriteOperations) > 0 {
			deniedOps = map[string]bool{}
			for _, op := range prof.DenyRecordWriteOperations {
				deniedOps[op] = true
			}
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
					}
					for _, form := range recordrelations.WriteForms() {
						for _, cols := range colSets {
							if form == recordrelations.WriteFormDelete && len(cols) > 0 {
								continue
							}
							if form != recordrelations.WriteFormDelete && len(cols) == 0 && rel.Write != nil {
								continue
							}
							for _, wctx := range recordrelations.WriteContexts() {
								for _, mode := range recordrelations.WriteModes() {
									if denyCoord && (mode != recordrelations.WriteModeNormal || !wctx.AdmitsWrite()) {
										continue
									}
									cells++
									wantOK, wantReason, wantOp := independentWriteOracle(readSet, writeSet, denied, allowedOps, deniedOps, rel, tc, form, cols, wctx, mode)
									got := reach.AuthorizeWrite(rel, recordrelations.WriteRequest{
										Form:      form,
										Columns:   cols,
										TargetRow: tc.targetRow,
										Context:   wctx,
										Mode:      mode,
									})
									if got.Allowed != wantOK {
										t.Fatalf("W1 mismatch: prof=%s rel=%s topo=%s form=%s cols=%v ctx=%s mode=%s denyCoord=%t: got allowed=%t (%v), want allowed=%t (%s)",
											prof.ID, rel.Name, tc.name, form, cols, wctx, mode, denyCoord, got.Allowed, got.Refusal, wantOK, wantReason)
									}
									if !wantOK {
										if got.Refusal == nil || got.Refusal.Reason != wantReason {
											t.Fatalf("W1 refusal mismatch: prof=%s rel=%s topo=%s form=%s cols=%v ctx=%s mode=%s: got %v, want reason %s",
												prof.ID, rel.Name, tc.name, form, cols, wctx, mode, got.Refusal, wantReason)
										}
										if wantReason == recordrelations.ReasonHostOwnedColumn && got.Refusal.Code != recordrelations.CodeHostOwned {
											t.Fatalf("W1 host-owned column refusal code = %q, want %q", got.Refusal.Code, recordrelations.CodeHostOwned)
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

type w1Broker struct {
	lease *shell.Lease
}

func (b w1Broker) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
	if operand != "records.db" {
		return nil, shell.ErrUnknownName
	}
	return b.lease, nil
}

func (b w1Broker) Guard(_ context.Context, _ []string, publish func() error) error {
	return publish()
}

type w1Budget struct{}

func (w1Budget) Reserve(context.Context, string, int64) (func(), error) { return func() {}, nil }

// TestAuthorityMatrixW1PreStagingAndServiceObservation verifies pre-staging
// SQL classification (including CTEs, conflict clauses, and scalar replace()),
// authorization under host context and read-only enforcement, real service
// execution on findings.SQLStore, and independent SQL SELECT readback through
// shell.Run without a competing vtab staging adapter.
func TestAuthorityMatrixW1PreStagingAndServiceObservation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "w1-findings.db")
	testdbseed.InsertSession(t, sqlDB, "sess-root-1", testdbseed.DefaultProjectID)
	store := findings.NewSQLStore(sqlDB)

	rel, ok := recordrelations.Lookup(string(recordrelations.SharedFindings))
	if !ok || rel.Write == nil {
		t.Fatal("shared_findings must be declared writable in recordrelations catalog")
	}

	workerReach := recordrelations.Reach{
		Kinds:      recordrelations.AllKinds(),
		WriteKinds: map[recordrelations.Kind]bool{recordrelations.SessionKind: true, recordrelations.CoordinationKind: true},
		Topology: recordrelations.Topology{
			SessionID:     "sess-w1",
			RootSessionID: "sess-root-1",
			WorkerID:      "w1",
			LegID:         "leg-1",
			IsWorker:      true,
		},
	}
	coordReach := recordrelations.Reach{
		Kinds:      recordrelations.AllKinds(),
		WriteKinds: map[recordrelations.Kind]bool{recordrelations.SessionKind: true, recordrelations.CoordinationKind: true},
		Topology: recordrelations.Topology{
			SessionID:           "sess-root-1",
			RootSessionID:       "sess-root-1",
			ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
		},
	}

	serviceCalls := 0
	authorizeAndApply := func(reach recordrelations.Reach, wctx recordrelations.WriteContext, mode recordrelations.WriteMode, readOnly bool, sqlStmt string) (recordrelations.WriteDecision, error) {
		classified, err := recordrelations.ClassifyWriteSQL(sqlStmt)
		if err != nil {
			return recordrelations.WriteDecision{}, err
		}
		dec := reach.AuthorizeWrite(rel, recordrelations.WriteRequest{
			Form:              classified.Form,
			Columns:           classified.Columns,
			Values:            classified.Values,
			Context:           wctx,
			Mode:              mode,
			ReadOnly:          readOnly,
			HasConflictClause: classified.HasConflictClause,
		})
		if !dec.Allowed {
			return dec, dec.Refusal
		}
		serviceCalls++
		summary, _ := classified.Values["summary"].(string)
		body, _ := classified.Values["body"].(string)
		ref, _ := classified.Values["ref"].(string)
		_, err = store.Append(ctx, reach.Topology.RootSessionID, reach.Topology.WorkerID, summary, ref, body)
		return dec, err
	}

	// 1. Host-owned column refused with COMMAND_DATABASE_HOST_OWNED.
	if dec, _ := authorizeAndApply(workerReach, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal, false,
		"INSERT INTO shared_findings(finding_id, summary, body, ref) VALUES ('forged', 's', 'b', 'r')"); dec.Allowed || dec.Refusal == nil || dec.Refusal.Code != recordrelations.CodeHostOwned {
		t.Fatalf("host column insert = %+v, want COMMAND_DATABASE_HOST_OWNED", dec)
	}

	// 2. Ask mode and ReadOnly flag refused before staging.
	if dec, _ := authorizeAndApply(workerReach, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeAsk, false,
		"INSERT INTO shared_findings(summary, body, ref) VALUES ('ask', 'b', 'r')"); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != recordrelations.ReasonReadOnlyMode {
		t.Fatalf("ask mode insert = %+v, want read_only", dec)
	}
	if dec, _ := authorizeAndApply(workerReach, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal, true,
		"INSERT INTO shared_findings(summary, body, ref) VALUES ('ro', 'b', 'r')"); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != recordrelations.ReasonReadOnlyMode {
		t.Fatalf("readonly flag insert = %+v, want read_only", dec)
	}

	// 3. Background context refused before staging.
	if dec, _ := authorizeAndApply(workerReach, recordrelations.WriteContextBackgroundJob, recordrelations.WriteModeNormal, false,
		"INSERT INTO shared_findings(summary, body, ref) VALUES ('bg', 'b', 'r')"); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != recordrelations.ReasonContextNotAllowed {
		t.Fatalf("background context insert = %+v, want write_context_not_allowed", dec)
	}

	// 4. Conflict clause refused before staging; scalar replace() admitted.
	if dec, _ := authorizeAndApply(workerReach, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal, false,
		"INSERT OR REPLACE INTO shared_findings(summary, body, ref) VALUES ('c', 'b', 'r')"); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != recordrelations.ReasonConflictClauseNotAllowed {
		t.Fatalf("conflict clause insert = %+v, want conflict_clause_not_allowed", dec)
	}

	// 5. Coordinator writing worker_leg relation refused.
	if dec, _ := authorizeAndApply(coordReach, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal, false,
		"INSERT INTO shared_findings(summary, body, ref) VALUES ('coord', 'b', 'r')"); dec.Allowed || dec.Refusal == nil || dec.Refusal.Reason != recordrelations.ReasonNotOwnWorker {
		t.Fatalf("coordinator insert into worker_leg = %+v, want not_own_worker", dec)
	}

	if serviceCalls != 0 {
		t.Fatalf("serviceCalls after refusals = %d, want 0", serviceCalls)
	}

	// 6. Admitted worker write (including in-flight worker under coordination deny)
	// applies once through findings.SQLStore and reads back via shell.Run SELECT.
	inFlightWorker := workerReach
	inFlightWorker.DeniedKinds = map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	dec, err := authorizeAndApply(inFlightWorker, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal, false,
		"INSERT INTO shared_findings(summary, body, ref) VALUES ('Verified SQL write', 'End to end body', 'lycaon/internal/foo.go:10')")
	contractcheck.FailErr(t, "admitted in-flight worker insert", err)
	if !dec.Allowed || dec.OperationID != "shared_findings.insert" || serviceCalls != 1 {
		t.Fatalf("admitted decision = %+v serviceCalls=%d, want shared_findings.insert and 1 call", dec, serviceCalls)
	}

	stored, err := store.List(ctx, "sess-root-1", 10)
	contractcheck.FailErr(t, "store.List", err)
	if len(stored) != 1 || stored[0].Summary != "Verified SQL write" || stored[0].Body != "End to end body" {
		t.Fatalf("durable store mismatch: %+v", stored)
	}

	readers := &recordrelations.Readers{
		SharedFindings: func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.SharedFindingsRow, error) {
			list, err := store.List(ctx, "sess-root-1", 50)
			if err != nil {
				return nil, err
			}
			out := make([]recordrelations.SharedFindingsRow, 0, len(list))
			for _, f := range list {
				agent := f.Agent
				ref := f.Ref
				out = append(out, recordrelations.SharedFindingsRow{
					FindingId: fmt.Sprintf("f-%d", f.ID),
					Seq:       f.ID,
					WorkerId:  &agent,
					Agent:     &agent,
					Summary:   f.Summary,
					Body:      f.Body,
					Ref:       &ref,
					CreatedAt: f.TS.UTC().Format("2006-01-02T15:04:05Z"),
				})
			}
			return out, nil
		},
	}
	var stdout, stderr bytes.Buffer
	lease := &shell.Lease{
		RootID:        "records",
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Records:       true,
		RecordReaders: readers,
		Reach:         &inFlightWorker,
		Validate:      func(context.Context) error { return nil },
		Authorize:     func(context.Context, string) error { return nil },
		Close:         func() error { return nil },
	}
	_, err = shell.Run(ctx, shell.Invocation{
		Args:   []string{"records.db", "SELECT summary, body, ref FROM shared_findings;"},
		Stdout: &stdout,
		Stderr: &stderr,
		Broker: w1Broker{lease: lease},
		Budget: w1Budget{},
	})
	contractcheck.FailErr(t, "SQL SELECT readback", err)
	if !strings.Contains(stdout.String(), "Verified SQL write") || !strings.Contains(stdout.String(), "End to end body") {
		t.Fatalf("SQL SELECT readback missing written row: %q", stdout.String())
	}
}
