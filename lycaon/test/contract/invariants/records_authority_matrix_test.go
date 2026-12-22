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

// w1ServiceReceipt records one independently observed service dispatch.
type w1ServiceReceipt struct {
	OperationID string
	Committed   bool
	Summary     string
}

// verifyW1ServiceAndStoreInvariant checks that independently observed service
// receipts, durable findings.SQLStore rows, and SQL SELECT readback agree
// exactly with expected committed writes — failing on broken dispatch, dropped
// commits, or leaked rolled-back writes.
func verifyW1ServiceAndStoreInvariant(
	ctx context.Context,
	store *findings.SQLStore,
	readers *recordrelations.Readers,
	reach *recordrelations.Reach,
	receipts []w1ServiceReceipt,
	wantSummaries []string,
) error {
	if len(receipts) != len(wantSummaries) {
		return fmt.Errorf("W1 service receipt count = %d, want %d", len(receipts), len(wantSummaries))
	}
	for i, rec := range receipts {
		if !rec.Committed || rec.Summary != wantSummaries[i] {
			return fmt.Errorf("W1 receipt[%d] = %+v, want committed summary %q", i, rec, wantSummaries[i])
		}
	}
	stored, err := store.List(ctx, "sess-root-1", 20)
	if err != nil {
		return fmt.Errorf("store.List: %w", err)
	}
	if len(stored) != len(wantSummaries) {
		return fmt.Errorf("W1 durable store count = %d, want %d", len(stored), len(wantSummaries))
	}
	var stdout, stderr bytes.Buffer
	lease := &shell.Lease{
		RootID:        "records",
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Records:       true,
		RecordReaders: readers,
		Reach:         reach,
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
	if err != nil {
		return fmt.Errorf("shell.Run readback: %w", err)
	}
	for _, want := range wantSummaries {
		if !strings.Contains(stdout.String(), want) {
			return fmt.Errorf("SQL SELECT readback missing %q: %q", want, stdout.String())
		}
	}
	return nil
}

// TestAuthorityMatrixW1BoundRowsAndDispatchRollbackInvariant verifies bound-row
// authorization, atomic refusal on multi-row statements, real SQL SELECT
// readback, and that broken dispatch or rollback leaks fail the W1 invariant.
func TestAuthorityMatrixW1BoundRowsAndDispatchRollbackInvariant(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "w1-findings.db")
	testdbseed.InsertSession(t, sqlDB, "sess-root-1", testdbseed.DefaultProjectID)
	store := findings.NewSQLStore(sqlDB)

	rel, ok := recordrelations.Lookup(string(recordrelations.SharedFindings))
	if !ok || rel.Write == nil {
		t.Fatal("shared_findings must be declared writable in recordrelations catalog")
	}

	inFlightWorker := recordrelations.Reach{
		Kinds:       recordrelations.AllKinds(),
		WriteKinds:  map[recordrelations.Kind]bool{recordrelations.SessionKind: true, recordrelations.CoordinationKind: true},
		DeniedKinds: map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
		Topology: recordrelations.Topology{
			SessionID:     "sess-w1",
			RootSessionID: "sess-root-1",
			WorkerID:      "w1",
			LegID:         "leg-1",
			IsWorker:      true,
		},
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

	// 1. Atomic refusal on multi-row bound statement where second row names a host column.
	decs, err := inFlightWorker.AuthorizeBoundStatement(rel, []recordrelations.BoundWriteRow{
		{
			Form:    recordrelations.WriteFormInsert,
			Columns: []string{"summary", "body", "ref"},
			Values:  map[string]any{"summary": "row-1", "body": "b1", "ref": "r1"},
			Context: recordrelations.WriteContextForegroundSQLite,
			Mode:    recordrelations.WriteModeNormal,
		},
		{
			Form:    recordrelations.WriteFormInsert,
			Columns: []string{"finding_id", "summary", "body", "ref"},
			Values:  map[string]any{"finding_id": "forged", "summary": "row-2", "body": "b2", "ref": "r2"},
			Context: recordrelations.WriteContextForegroundSQLite,
			Mode:    recordrelations.WriteModeNormal,
		},
	})
	if decs != nil || err == nil {
		t.Fatalf("expected atomic refusal on multi-row host-column statement, got (%+v, %v)", decs, err)
	}

	// 2. Admitted bound row commits through findings.SQLStore and satisfies W1 invariant.
	admitted, err := inFlightWorker.AuthorizeBoundStatement(rel, []recordrelations.BoundWriteRow{{
		Form:    recordrelations.WriteFormInsert,
		Columns: []string{"summary", "body", "ref"},
		Values:  map[string]any{"summary": "Verified bound write", "body": "Bound body", "ref": "lycaon/internal/foo.go:10"},
		Context: recordrelations.WriteContextForegroundSQLite,
		Mode:    recordrelations.WriteModeNormal,
	}})
	contractcheck.FailErr(t, "AuthorizeBoundStatement admitted", err)
	if len(admitted) != 1 || admitted[0].OperationID != "shared_findings.insert" {
		t.Fatalf("admitted = %+v, want shared_findings.insert", admitted)
	}
	_, err = store.Append(ctx, inFlightWorker.Topology.RootSessionID, inFlightWorker.Topology.WorkerID, "Verified bound write", "lycaon/internal/foo.go:10", "Bound body")
	contractcheck.FailErr(t, "store.Append", err)
	receipts := []w1ServiceReceipt{{OperationID: admitted[0].OperationID, Committed: true, Summary: "Verified bound write"}}
	contractcheck.FailErr(t, "W1 invariant on committed write",
		verifyW1ServiceAndStoreInvariant(ctx, store, readers, &inFlightWorker, receipts, []string{"Verified bound write"}))

	// 3. Demonstrate broken dispatch (missing/duplicated receipt) and leaked rollback fail the W1 invariant.
	if err := verifyW1ServiceAndStoreInvariant(ctx, store, readers, &inFlightWorker, nil, []string{"Verified bound write"}); err == nil {
		t.Fatal("W1 invariant failed to catch broken/missing dispatch receipt")
	}
	leakedRollback := append(slices.Clone(receipts), w1ServiceReceipt{OperationID: "shared_findings.insert", Committed: false, Summary: "rolled back"})
	if err := verifyW1ServiceAndStoreInvariant(ctx, store, readers, &inFlightWorker, leakedRollback, []string{"Verified bound write"}); err == nil {
		t.Fatal("W1 invariant failed to catch rolled-back write leaking a service receipt")
	}
}
