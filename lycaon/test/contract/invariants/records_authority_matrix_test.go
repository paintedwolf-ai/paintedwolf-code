package invariants_test

import (
	"bytes"
	"context"
	"errors"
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
// profile effective kinds, resolved deny rules, topology ownership facts, and
// the compiled relation catalog — never calling Reach.AuthorizeWrite.
func independentWriteOracle(
	readKinds, writeKinds, deniedKinds map[recordrelations.Kind]bool,
	rel recordrelations.Relation,
	tc topologyCase,
	form recordrelations.WriteFormKind,
	cols []string,
	wctx recordrelations.WriteContext,
	mode recordrelations.WriteMode,
) (bool, recordrelations.WriteRefusalReason) {
	if wctx != recordrelations.WriteContextForegroundSQLite && wctx != recordrelations.WriteContextForegroundPython {
		return false, recordrelations.ReasonContextNotAllowed
	}
	if mode != recordrelations.WriteModeNormal {
		return false, recordrelations.ReasonReadOnlyMode
	}
	if rel.Write == nil {
		return false, recordrelations.ReasonReadOnlyRelation
	}
	if deniedKinds[rel.Kind] {
		return false, recordrelations.ReasonRoleDenied
	}
	if !readKinds[rel.Kind] || !writeKinds[rel.Kind] {
		return false, recordrelations.ReasonWithheldKind
	}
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

// TestAuthorityMatrixW1CatalogSweep sweeps every compiled relation from
// recordrelations.All() (no second relation inventory) × every bundled profile
// + v1.0.2 released overlay profile × every topology × every write form ×
// columns × contexts × modes (including Ask mode and denied coordination rule)
// against the independent oracle.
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

	profiles := append(bundled, narrowedProfile)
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
									if denyCoord && (mode != recordrelations.WriteModeNormal || !wctx.AdmitsWrite()) {
										continue
									}
									cells++
									wantOK, wantReason := independentWriteOracle(readSet, writeSet, denied, rel, tc, form, cols, wctx, mode)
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
									} else if got.Settles != rel.Write.Settles || got.Service != rel.Write.Service || got.Effect != rel.Write.Effect {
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

// TestAuthorityMatrixW1BoundSQLAdapterEndToEnd drives actual SQL statements
// through shell.Run -> admit -> recordsql (vtab.Updater + vtab.Transactional) ->
// real findings.SQLStore, and observes both the durable store and SQL SELECT
// readback independently.
func TestAuthorityMatrixW1BoundSQLAdapterEndToEnd(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "w1-findings.db")
	testdbseed.InsertSession(t, sqlDB, "sess-root-1", testdbseed.DefaultProjectID)
	store := findings.NewSQLStore(sqlDB)

	serviceCalls := 0
	writers := recordrelations.WriterFunc(func(ctx context.Context, w recordrelations.CommittedWrite) error {
		if w.Relation != recordrelations.SharedFindings {
			return fmt.Errorf("unexpected relation %s", w.Relation)
		}
		serviceCalls++
		summary, _ := w.Values["summary"].(string)
		body, _ := w.Values["body"].(string)
		ref, _ := w.Values["ref"].(string)
		_, err := store.Append(ctx, w.Topology.RootSessionID, w.Topology.WorkerID, summary, ref, body)
		return err
	})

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

	runSQL := func(reach *recordrelations.Reach, wctx recordrelations.WriteContext, mode recordrelations.WriteMode, stmts ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		lease := &shell.Lease{
			RootID:        "records",
			ReadOnly:      true,
			New:           true,
			Memory:        true,
			Records:       true,
			RecordReaders: readers,
			RecordWriters: writers,
			Reach:         reach,
			Validate:      func(context.Context) error { return nil },
			Authorize:     func(context.Context, string) error { return nil },
			Close:         func() error { return nil },
		}
		args := append([]string{"records.db"}, stmts...)
		_, err := shell.Run(ctx, shell.Invocation{
			Args:         args,
			Stdout:       &stdout,
			Stderr:       &stderr,
			Broker:       w1Broker{lease: lease},
			Budget:       w1Budget{},
			WriteContext: wctx,
			WriteMode:    mode,
		})
		return stdout.String(), err
	}

	workerReach := &recordrelations.Reach{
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
	coordReach := &recordrelations.Reach{
		Kinds:      recordrelations.AllKinds(),
		WriteKinds: recordrelations.DefaultWriteKinds(),
		Topology: recordrelations.Topology{
			SessionID:           "sess-root-1",
			RootSessionID:       "sess-root-1",
			ChildWorkerSessions: map[string]string{"w1": "sess-w1"},
		},
	}

	// 1. Refused: host-owned column finding_id named -> COMMAND_DATABASE_HOST_OWNED, 0 rows stored.
	_, err = runSQL(workerReach, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal,
		"INSERT INTO shared_findings(finding_id, summary, body, ref) VALUES ('forged', 's', 'b', 'r')")
	var writeErr *recordrelations.WriteError
	if !errors.As(err, &writeErr) || writeErr.Code != recordrelations.CodeHostOwned {
		t.Fatalf("host column insert err = %v, want COMMAND_DATABASE_HOST_OWNED", err)
	}

	// 2. Refused: read-only Ask mode -> 0 rows stored.
	_, err = runSQL(workerReach, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeAsk,
		"INSERT INTO shared_findings(summary, body, ref) VALUES ('ask', 'b', 'r')")
	if !errors.As(err, &writeErr) || writeErr.Reason != recordrelations.ReasonReadOnlyMode {
		t.Fatalf("ask mode insert err = %v, want read_only", err)
	}

	// 3. Refused: background context -> write_context_not_allowed, 0 rows stored.
	_, err = runSQL(workerReach, recordrelations.WriteContextBackgroundJob, recordrelations.WriteModeNormal,
		"INSERT INTO shared_findings(summary, body, ref) VALUES ('bg', 'b', 'r')")
	if !errors.As(err, &writeErr) || writeErr.Reason != recordrelations.ReasonContextNotAllowed {
		t.Fatalf("background context insert err = %v, want write_context_not_allowed", err)
	}

	// 4. Refused: coordinator writing worker_leg relation -> not_own_worker, 0 rows stored.
	_, err = runSQL(coordReach, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal,
		"INSERT INTO shared_findings(summary, body, ref) VALUES ('coord', 'b', 'r')")
	if !errors.As(err, &writeErr) || writeErr.Reason != recordrelations.ReasonNotOwnWorker {
		t.Fatalf("coordinator insert into worker_leg err = %v, want not_own_worker", err)
	}

	// 5. Refused: denied coordination rule during running round -> role_denied, 0 rows stored.
	deniedWorker := *workerReach
	deniedWorker.DeniedKinds = map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	_, err = runSQL(&deniedWorker, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal,
		"INSERT INTO shared_findings(summary, body, ref) VALUES ('denied', 'b', 'r')")
	if !errors.As(err, &writeErr) || writeErr.Reason != recordrelations.ReasonRoleDenied {
		t.Fatalf("denied coordination insert err = %v, want role_denied", err)
	}

	// 6. Rolled-back transaction -> 0 service calls, 0 rows stored.
	_, err = runSQL(workerReach, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal,
		"BEGIN; INSERT INTO shared_findings(summary, body, ref) VALUES ('rolled back', 'b', 'r'); ROLLBACK;")
	contractcheck.FailErr(t, "rollback script", err)
	if serviceCalls != 0 {
		t.Fatalf("serviceCalls after refusals + rollback = %d, want 0", serviceCalls)
	}
	storedBefore, err := store.List(ctx, "sess-root-1", 10)
	contractcheck.FailErr(t, "store.List before commit", err)
	if len(storedBefore) != 0 {
		t.Fatalf("expected 0 stored findings before commit, got %d", len(storedBefore))
	}

	// 7. Admitted commit via SQL INSERT + SQL SELECT readback in same session.
	out, err := runSQL(workerReach, recordrelations.WriteContextForegroundSQLite, recordrelations.WriteModeNormal,
		"INSERT INTO shared_findings(summary, body, ref) VALUES ('Verified SQL write', 'End to end body', 'lycaon/internal/foo.go:10'); SELECT summary, body, ref FROM shared_findings;")
	contractcheck.FailErr(t, "admitted insert + readback", err)
	if serviceCalls != 1 {
		t.Fatalf("serviceCalls after single commit = %d, want 1", serviceCalls)
	}
	storedAfter, err := store.List(ctx, "sess-root-1", 10)
	contractcheck.FailErr(t, "store.List after commit", err)
	if len(storedAfter) != 1 || storedAfter[0].Summary != "Verified SQL write" || storedAfter[0].Body != "End to end body" || storedAfter[0].Ref != "lycaon/internal/foo.go:10" {
		t.Fatalf("durable store mismatch: %+v", storedAfter)
	}
	if !strings.Contains(out, "Verified SQL write") || !strings.Contains(out, "End to end body") {
		t.Fatalf("SQL SELECT readback missing written row: %q", out)
	}
}
