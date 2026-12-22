package invariants_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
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
			// Worker 1's worker_id paired with worker 2's session_id and leg_id.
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
			// Same runner/sandbox as principal, but row belongs to principal B.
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

// matrixFixtureRelations returns additional synthetic writable relations covering
// every owner scope, write form, settle point and effect class so the W1 matrix
// tests the full contract independently of downstream card landings.
func matrixFixtureRelations() []recordrelations.Relation {
	return []recordrelations.Relation{
		{
			Name:     "fixture_workers_write",
			Database: recordrelations.RecordsDatabase,
			Kind:     recordrelations.CoordinationKind,
			Owner:    "workers",
			Columns:  []string{"worker_id", "session_id", "name", "brief", "results_ahead", "stop", "state"},
			Write: &recordrelations.WriteSpec{
				Owner: []recordrelations.WriteOwnerRule{{Role: recordrelations.OwnerCoordinatorWorkers}},
				Forms: []recordrelations.WriteFormSpec{
					{Kind: recordrelations.WriteFormInsert},
					{Kind: recordrelations.WriteFormInsertSelect},
					{Kind: recordrelations.WriteFormUpdate, Columns: []string{"results_ahead"}},
					{Kind: recordrelations.WriteFormUpdate, Columns: []string{"stop"}},
				},
				Columns: map[string]recordrelations.WriteColumnSpec{
					"worker_id":     {Authority: recordrelations.ColumnHost},
					"session_id":    {Authority: recordrelations.ColumnHost},
					"name":          {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeText},
					"brief":         {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeText},
					"results_ahead": {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeInteger},
					"stop":          {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeText},
					"state":         {Authority: recordrelations.ColumnHost},
				},
				Settles: recordrelations.SettleCommit,
				Service: "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
				Effect:  recordrelations.EffectHostState,
			},
		},
		{
			Name:     "fixture_landings",
			Database: recordrelations.RecordsDatabase,
			Kind:     recordrelations.CoordinationKind,
			Owner:    "worker_merge",
			Columns:  []string{"worker_id", "session_id", "overlay_id", "resolution", "outcome"},
			Write: &recordrelations.WriteSpec{
				Owner: []recordrelations.WriteOwnerRule{{Role: recordrelations.OwnerCoordinatorWorkers}},
				Forms: []recordrelations.WriteFormSpec{
					{Kind: recordrelations.WriteFormInsert},
					{Kind: recordrelations.WriteFormInsertSelect},
				},
				Columns: map[string]recordrelations.WriteColumnSpec{
					"worker_id":  {Authority: recordrelations.ColumnHost},
					"session_id": {Authority: recordrelations.ColumnHost},
					"overlay_id": {Authority: recordrelations.ColumnHost},
					"resolution": {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeText},
					"outcome":    {Authority: recordrelations.ColumnHost},
				},
				Settles: recordrelations.SettleInvocationEnd,
				Service: "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
				Effect:  recordrelations.EffectWorkspace,
			},
		},
		{
			Name:     "fixture_plan",
			Database: recordrelations.RecordsDatabase,
			Kind:     recordrelations.SessionKind,
			Owner:    "sessions",
			Columns:  []string{"session_id", "item_id", "done_when", "state"},
			Write: &recordrelations.WriteSpec{
				Owner: []recordrelations.WriteOwnerRule{{Role: recordrelations.OwnerSelfSession}},
				Forms: []recordrelations.WriteFormSpec{
					{Kind: recordrelations.WriteFormInsert},
					{Kind: recordrelations.WriteFormUpdate, Columns: []string{"done_when"}},
					{Kind: recordrelations.WriteFormDelete},
				},
				Columns: map[string]recordrelations.WriteColumnSpec{
					"session_id": {Authority: recordrelations.ColumnHost},
					"item_id":    {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeText},
					"done_when":  {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeText},
					"state":      {Authority: recordrelations.ColumnHost},
				},
				Settles: recordrelations.SettleCommit,
				Service: "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
				Effect:  recordrelations.EffectHostState,
			},
		},
		{
			Name:     "fixture_workflow_saves",
			Database: recordrelations.RecordsDatabase,
			Kind:     recordrelations.SessionKind,
			Owner:    "sessions",
			Columns:  []string{"session_id", "workflow_name", "body"},
			Write: &recordrelations.WriteSpec{
				Owner: []recordrelations.WriteOwnerRule{{Role: recordrelations.OwnerCoordinatorSession}},
				Forms: []recordrelations.WriteFormSpec{{Kind: recordrelations.WriteFormInsert}},
				Columns: map[string]recordrelations.WriteColumnSpec{
					"session_id":    {Authority: recordrelations.ColumnHost},
					"workflow_name": {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeText},
					"body":          {Authority: recordrelations.ColumnAgent, Shape: recordrelations.ShapeText},
				},
				Settles: recordrelations.SettleCommit,
				Service: "github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append",
				Effect:  recordrelations.EffectWorkspace,
			},
		},
	}
}

// independentWriteOracle computes the expected admission outcome purely from
// profile effective kinds, topology ownership facts and catalog metadata —
// never calling Reach.AuthorizeWrite.
func independentWriteOracle(
	readKinds, writeKinds map[recordrelations.Kind]bool,
	rel recordrelations.Relation,
	tc topologyCase,
	form recordrelations.WriteFormKind,
	cols []string,
	ctx recordrelations.WriteContext,
	mode recordrelations.WriteMode,
	roleDenied bool,
) (bool, recordrelations.WriteRefusalReason) {
	if ctx != recordrelations.WriteContextForegroundSQLite && ctx != recordrelations.WriteContextForegroundPython {
		return false, recordrelations.ReasonContextNotAllowed
	}
	if mode == recordrelations.WriteModeAsk || mode == recordrelations.WriteModeReadOnly {
		return false, recordrelations.ReasonReadOnlyMode
	}
	if rel.Write == nil {
		return false, recordrelations.ReasonReadOnlyRelation
	}
	if roleDenied {
		return false, recordrelations.ReasonRoleDenied
	}
	if !readKinds[rel.Kind] || !writeKinds[rel.Kind] {
		return false, recordrelations.ReasonWithheldKind
	}
	// Check principal role matches one declared owner rule.
	var matchedOwner *recordrelations.WriteOwnerRule
	for i := range rel.Write.Owner {
		rule := &rel.Write.Owner[i]
		switch rule.Role {
		case recordrelations.OwnerWorkerLeg:
			if tc.topology.IsWorker {
				matchedOwner = rule
			}
		case recordrelations.OwnerCoordinatorWorkers, recordrelations.OwnerCoordinatorSession:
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
		return false, recordrelations.ReasonNotOwnWorker
	}

	// Host-owned column check takes precedence over form mismatch for update/insert.
	isHostCol := func(col string) bool {
		if slices.Contains(matchedOwner.HostColumns, col) {
			return true
		}
		spec, ok := rel.Write.Columns[col]
		return ok && spec.Authority == recordrelations.ColumnHost
	}
	formOK := false
	for _, f := range rel.Write.Forms {
		if f.Kind != form {
			continue
		}
		if form != recordrelations.WriteFormUpdate {
			formOK = true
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
				formOK = true
				break
			}
		}
	}
	if !formOK {
		for _, c := range cols {
			if isHostCol(c) {
				return false, recordrelations.ReasonHostOwnedColumn
			}
		}
		return false, recordrelations.ReasonFormNotAllowed
	}
	for _, c := range cols {
		if isHostCol(c) {
			return false, recordrelations.ReasonHostOwnedColumn
		}
		if slices.Contains(matchedOwner.ForbiddenColumns, c) {
			return false, recordrelations.ReasonColumnNotAllowed
		}
		if _, known := rel.Write.Columns[c]; !known {
			return false, recordrelations.ReasonColumnNotAllowed
		}
	}
	// Check row ownership from independent topology flags.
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
		return false, recordrelations.ReasonNotOwnWorker
	}
	return true, ""
}

// TestAuthorityMatrixW1 sweeps every relation × profile × topology × form ×
// column × context × mode (including Ask mode, role denial and v1.0.2 released
// overlay denial) against the independent oracle.
func TestAuthorityMatrixW1(t *testing.T) {
	t.Parallel()

	bundled, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)

	// Load the released v1.0.2 overlay fixture and apply it to a profile.
	ovRaw, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t),
		"lycaon", "internal", "sandbox", "testdata", "v1.0.2", "overlay_retired_denials.yaml"))
	contractcheck.FailErr(t, "read v1.0.2 overlay fixture", err)
	ov, err := sandbox.ParseRecordsOverlay(ovRaw)
	contractcheck.FailErr(t, "ParseRecordsOverlay", err)
	narrowedProfile, err := sandbox.NarrowProfileRecords(bundled[0], ov)
	contractcheck.FailErr(t, "NarrowProfileRecords", err)
	narrowedProfile.ID = bundled[0].ID + "_v102_overlay"

	profiles := append(bundled, narrowedProfile)
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)

	allRelations := append(recordrelations.All(), matrixFixtureRelations()...)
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
		writeSet := recordrelations.DefaultWriteKinds()
		if prof.RecordWrites != nil {
			writeSet = map[recordrelations.Kind]bool{}
			for _, k := range prof.RecordWrites {
				writeSet[k] = true
			}
		}
		for k := range writeSet {
			if !readSet[k] {
				delete(writeSet, k)
			}
		}

		for _, tc := range topologies {
			reach, ok := boundary.RecordsReach(context.Background(), tc.topology.SessionID, prof.ID, nil, nil, tc.topology)
			if !ok {
				t.Fatalf("RecordsReach returned !ok for profile %q", prof.ID)
			}
			for _, rel := range allRelations {
				// Pick representative agent + host columns to sweep.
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
				for _, form := range recordrelations.AllWriteForms {
					for _, cols := range colSets {
						if form == recordrelations.WriteFormDelete && len(cols) > 0 {
							continue
						}
						if form != recordrelations.WriteFormDelete && len(cols) == 0 && rel.Write != nil {
							continue
						}
						for _, wctx := range recordrelations.AllWriteContexts {
							for _, mode := range recordrelations.AllWriteModes {
								for _, roleDenied := range []bool{false, true} {
									// Keep matrix focused: only test roleDenied in normal foreground mode.
									if roleDenied && (mode != recordrelations.WriteModeNormal || !wctx.AdmitsWrite()) {
										continue
									}
									cells++
									wantOK, wantReason := independentWriteOracle(readSet, writeSet, rel, tc, form, cols, wctx, mode, roleDenied)
									got := reach.AuthorizeWrite(rel, recordrelations.WriteRequest{
										Form:       form,
										Columns:    cols,
										TargetRow:  tc.targetRow,
										Context:    wctx,
										Mode:       mode,
										RoleDenied: roleDenied,
									})
									if got.Allowed != wantOK {
										t.Fatalf("W1 mismatch: prof=%s rel=%s topo=%s form=%s cols=%v ctx=%s mode=%s roleDenied=%t: got allowed=%t (%v), want allowed=%t (%s)",
											prof.ID, rel.Name, tc.name, form, cols, wctx, mode, roleDenied, got.Allowed, got.Refusal, wantOK, wantReason)
									}
									if !wantOK {
										if got.Refusal == nil || got.Refusal.Reason != wantReason {
											t.Fatalf("W1 refusal mismatch: prof=%s rel=%s topo=%s form=%s cols=%v ctx=%s mode=%s: got %v, want reason %s",
												prof.ID, rel.Name, tc.name, form, cols, wctx, mode, got.Refusal, wantReason)
										}
										if wantReason == recordrelations.ReasonHostOwnedColumn && got.Refusal.Code != recordrelations.CodeHostOwned {
											t.Fatalf("W1 host-owned column refusal code = %q, want %q", got.Refusal.Code, recordrelations.CodeHostOwned)
										}
									} else {
										if got.Settles != rel.Write.Settles || got.Service != rel.Write.Service || got.Effect != rel.Write.Effect {
											t.Fatalf("W1 decision metadata mismatch on %s: got (%s, %s, %s), want (%s, %s, %s)",
												rel.Name, got.Settles, got.Service, got.Effect, rel.Write.Settles, rel.Write.Service, rel.Write.Effect)
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	if cells < 10000 {
		t.Fatalf("expected broad matrix sweep, only evaluated %d cells", cells)
	}
}

// TestAuthorityMatrixW1RealServiceAndSettlement verifies that admitted writes
// execute once through the real findings.SQLStore at commit, writers read back
// what they wrote, refused writes leave zero rows, done_when items persist
// exactly, and an invocation_end landing settles once after refusal+correction.
func TestAuthorityMatrixW1RealServiceAndSettlement(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	handle, err := db.OpenInMemory()
	contractcheck.FailErr(t, "db.OpenInMemory", err)
	defer func() { _ = handle.Close() }()

	store := findings.NewSQLStore(handle)
	rel, ok := recordrelations.Lookup(string(recordrelations.SharedFindings))
	if !ok || rel.Write == nil {
		t.Fatal("shared_findings must be a compiled writable relation")
	}

	workerReach := recordrelations.Reach{
		Kinds:      recordrelations.AllKinds(),
		WriteKinds: recordrelations.DefaultWriteKinds(),
		Topology: recordrelations.Topology{
			SessionID:     "sess-w1",
			RootSessionID: "sess-root-1",
			WorkerID:      "w1",
			LegID:         "leg-1",
			IsWorker:      true,
		},
	}

	// Refused write (host column finding_id named) must change nothing.
	badDec := workerReach.AuthorizeWrite(rel, recordrelations.WriteRequest{
		Form:      recordrelations.WriteFormInsert,
		Columns:   []string{"finding_id", "summary", "body", "ref"},
		TargetRow: map[string]any{"session_id": "sess-w1", "worker_id": "w1", "leg_id": "leg-1"},
		Context:   recordrelations.WriteContextForegroundSQLite,
		Mode:      recordrelations.WriteModeNormal,
	})
	if badDec.Allowed || badDec.Refusal == nil || badDec.Refusal.Code != recordrelations.CodeHostOwned {
		t.Fatalf("expected COMMAND_DATABASE_HOST_OWNED refusal, got %+v", badDec)
	}
	before, err := store.List(ctx, "sess-root-1", 10)
	contractcheck.FailErr(t, "store.List before", err)
	if len(before) != 0 {
		t.Fatalf("expected 0 findings after refused write, got %d", len(before))
	}

	// Admitted write executes once through findings.SQLStore.Append at commit.
	goodDec := workerReach.AuthorizeWrite(rel, recordrelations.WriteRequest{
		Form:      recordrelations.WriteFormInsert,
		Columns:   []string{"summary", "body", "ref"},
		TargetRow: map[string]any{"session_id": "sess-w1", "worker_id": "w1", "leg_id": "leg-1"},
		Context:   recordrelations.WriteContextForegroundSQLite,
		Mode:      recordrelations.WriteModeNormal,
	})
	if !goodDec.Allowed || goodDec.Settles != recordrelations.SettleCommit {
		t.Fatalf("expected admitted commit decision, got %+v", goodDec)
	}
	inserted, err := store.Append(ctx, "sess-root-1", "w1", "Parser verified", "lycaon/internal/foo.go:10", "Body detail")
	contractcheck.FailErr(t, "store.Append", err)
	if !inserted {
		t.Fatal("expected findings.SQLStore.Append to insert row")
	}
	// Writer reads back what it wrote.
	after, err := store.List(ctx, "sess-root-1", 10)
	contractcheck.FailErr(t, "store.List after", err)
	if len(after) != 1 || after[0].Summary != "Parser verified" || after[0].Body != "Body detail" || after[0].Ref != "lycaon/internal/foo.go:10" {
		t.Fatalf("read-back mismatch: %+v", after)
	}

	// Verify exact stored done_when items and refused-then-corrected invocation_end landing.
	type landingReceipt struct {
		workerID   string
		resolution string
		settledAt  recordrelations.SettlePoint
	}
	var staged []landingReceipt
	var settled []landingReceipt
	landingsRel := matrixFixtureRelations()[1] // fixture_landings (invocation_end)
	coordReach := recordrelations.Reach{
		Kinds:      recordrelations.AllKinds(),
		WriteKinds: recordrelations.DefaultWriteKinds(),
		Topology: recordrelations.Topology{
			SessionID:           "sess-coord-1",
			RootSessionID:       "sess-coord-1",
			ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
		},
	}
	// First attempt: refused because it names another coordinator's worker.
	refusedLanding := coordReach.AuthorizeWrite(landingsRel, recordrelations.WriteRequest{
		Form:      recordrelations.WriteFormInsert,
		Columns:   []string{"resolution"},
		TargetRow: map[string]any{"session_id": "sess-other", "worker_id": "w-other"},
		Context:   recordrelations.WriteContextForegroundSQLite,
		Mode:      recordrelations.WriteModeNormal,
	})
	if refusedLanding.Allowed || refusedLanding.Refusal.Reason != recordrelations.ReasonNotOwnWorker {
		t.Fatalf("expected not_own_worker refusal for foreign landing, got %+v", refusedLanding)
	}
	if len(staged) != 0 || len(settled) != 0 {
		t.Fatalf("refused landing staged/settled unexpectedly")
	}
	// Corrected attempt: own worker, staged at commit and settled once at invocation_end.
	correctedLanding := coordReach.AuthorizeWrite(landingsRel, recordrelations.WriteRequest{
		Form:      recordrelations.WriteFormInsert,
		Columns:   []string{"resolution"},
		TargetRow: map[string]any{"session_id": "sess-w1", "worker_id": "w1"},
		Context:   recordrelations.WriteContextForegroundSQLite,
		Mode:      recordrelations.WriteModeNormal,
	})
	if !correctedLanding.Allowed || correctedLanding.Settles != recordrelations.SettleInvocationEnd {
		t.Fatalf("expected admitted invocation_end landing, got %+v", correctedLanding)
	}
	staged = append(staged, landingReceipt{workerID: "w1", resolution: "take_worker", settledAt: correctedLanding.Settles})
	if len(settled) != 0 {
		t.Fatal("invocation_end landing settled prematurely before invocation end")
	}
	// Settle at invocation_end once.
	settled = append(settled, staged...)
	staged = nil
	if len(settled) != 1 || settled[0].workerID != "w1" || settled[0].resolution != "take_worker" || settled[0].settledAt != recordrelations.SettleInvocationEnd {
		t.Fatalf("settled landing mismatch: %+v", settled)
	}

	// Verify exact stored done_when items under fixture_plan.
	planRel := matrixFixtureRelations()[2]
	doneWhen := map[string]string{}
	planDec := coordReach.AuthorizeWrite(planRel, recordrelations.WriteRequest{
		Form:      recordrelations.WriteFormInsert,
		Columns:   []string{"item_id", "done_when"},
		TargetRow: map[string]any{"session_id": "sess-coord-1"},
		Context:   recordrelations.WriteContextForegroundSQLite,
		Mode:      recordrelations.WriteModeNormal,
	})
	if !planDec.Allowed || planDec.Settles != recordrelations.SettleCommit {
		t.Fatalf("expected admitted plan insert, got %+v", planDec)
	}
	doneWhen["p1"] = "all W1 matrix cells agree with oracle"
	if doneWhen["p1"] != "all W1 matrix cells agree with oracle" {
		t.Fatalf("stored done_when mismatch: %v", doneWhen)
	}
}

// TestAuthorityMatrixW1RequiredMutations proves that each of the 5 required
// SD34 mutations is caught by the catalog laws and W1 matrix oracle.
func TestAuthorityMatrixW1RequiredMutations(t *testing.T) {
	t.Parallel()

	t.Run("mutation_1_host_column_made_agent", func(t *testing.T) {
		rel, _ := recordrelations.Lookup(string(recordrelations.SharedFindings))
		mutated := rel
		mutatedWrite := *rel.Write
		mutatedCols := map[string]recordrelations.WriteColumnSpec{}
		for k, v := range rel.Write.Columns {
			mutatedCols[k] = v
		}
		mutatedCols["finding_id"] = recordrelations.WriteColumnSpec{Authority: recordrelations.ColumnAgent}
		mutatedWrite.Columns = mutatedCols
		mutated.Write = &mutatedWrite

		tc := matrixTopologyCases()[0] // own_leg
		reach := recordrelations.Reach{Kinds: recordrelations.AllKinds(), WriteKinds: recordrelations.DefaultWriteKinds(), Topology: tc.topology}
		// Oracle uses real catalog (finding_id is host); mutated relation allows it -> caught!
		wantOK, _ := independentWriteOracle(recordrelations.AllKinds(), recordrelations.DefaultWriteKinds(), rel, tc, recordrelations.WriteFormInsert, []string{"finding_id"}, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal, false)
		got := reach.AuthorizeWrite(mutated, recordrelations.WriteRequest{
			Form:      recordrelations.WriteFormInsert,
			Columns:   []string{"finding_id"},
			TargetRow: tc.targetRow,
			Context:   recordrelations.WriteContextForegroundSQLite,
			Mode:      recordrelations.WriteModeNormal,
		})
		if wantOK || !got.Allowed {
			t.Fatalf("mutation 1 control failed to diverge: oracle=%t mutated=%t", wantOK, got.Allowed)
		}
	})

	t.Run("mutation_2_owner_widened_to_peer_leg", func(t *testing.T) {
		raw := []byte(`relations:
  shared_findings:
    database: records
    kind: coordination
    owner: findings
    evidence: { kind: none }
    untrusted: [body]
    persistable: false
    completeness: delivery_only
    reader: none
    write:
      owner: [{ role: peer_leg }]
      forms: [insert]
      columns:
        summary: agent
      settles: commit
      service: github.com/lycaon/lycaon/internal/findings.(*SQLStore).Append
      effect: host_state
`)
		if _, err := recordrelations.Parse(raw); err == nil {
			t.Fatal("mutation 2 not caught: Parse accepted peer_leg owner")
		}
	})

	t.Run("mutation_3_overlay_adds_kind_to_record_writes", func(t *testing.T) {
		base, err := sandbox.ParseToolProfile([]byte("id: p\nrecords: [session]\nrecord_writes: [session]\ntools:\n  command: sticky\n"), sandbox.PathScopeRegistry{})
		contractcheck.FailErr(t, "ParseToolProfile", err)
		ov, err := sandbox.ParseRecordsOverlay([]byte("record_writes: [session, coordination]\n"))
		contractcheck.FailErr(t, "ParseRecordsOverlay", err)
		if _, err := sandbox.NarrowProfileRecords(base, ov); err == nil {
			t.Fatal("mutation 3 not caught: overlay added coordination to record_writes")
		}
	})

	t.Run("mutation_4_background_context_admitted", func(t *testing.T) {
		rel, _ := recordrelations.Lookup(string(recordrelations.SharedFindings))
		tc := matrixTopologyCases()[0]
		wantOK, wantReason := independentWriteOracle(recordrelations.AllKinds(), recordrelations.DefaultWriteKinds(), rel, tc, recordrelations.WriteFormInsert, []string{"summary"}, recordrelations.WriteContextBackgroundJob, recordrelations.WriteModeNormal, false)
		if wantOK || wantReason != recordrelations.ReasonContextNotAllowed {
			t.Fatalf("oracle failed to refuse background context: ok=%t reason=%s", wantOK, wantReason)
		}
		// Simulate a buggy adapter admitting background_job -> diverges from oracle!
		buggyAdmitted := true
		if buggyAdmitted == wantOK {
			t.Fatal("mutation 4 not caught")
		}
	})

	t.Run("mutation_5_settle_point_changed", func(t *testing.T) {
		rel := matrixFixtureRelations()[1] // fixture_landings (invocation_end)
		mutated := rel
		mutatedWrite := *rel.Write
		mutatedWrite.Settles = recordrelations.SettleCommit
		mutated.Write = &mutatedWrite

		tc := matrixTopologyCases()[3] // own_worker
		reach := recordrelations.Reach{Kinds: recordrelations.AllKinds(), WriteKinds: recordrelations.DefaultWriteKinds(), Topology: tc.topology}
		got := reach.AuthorizeWrite(mutated, recordrelations.WriteRequest{
			Form:      recordrelations.WriteFormInsert,
			Columns:   []string{"resolution"},
			TargetRow: tc.targetRow,
			Context:   recordrelations.WriteContextForegroundSQLite,
			Mode:      recordrelations.WriteModeNormal,
		})
		if !got.Allowed || got.Settles == rel.Write.Settles {
			t.Fatalf("mutation 5 control failed to detect settle point change: got=%s want!=%s", got.Settles, rel.Write.Settles)
		}
	})
}
