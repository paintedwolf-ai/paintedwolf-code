package promptrender

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// withRevokedDatabaseProgram adds the recipient whose command schema is still
// offered while its program authority is gone. Its view can be valid without
// authorizing even .tables.
func withRevokedDatabaseProgram(cells []oarproducers.AuthCell) ([]oarproducers.AuthCell, error) {
	for _, cell := range cells {
		if !cell.IsBoundary || cell.Reach.Status("command") != toolreach.Callable || !cell.Reach.AcceptsField("command", "command") {
			continue
		}
		cell.Label += "/database-no-program"
		cell.Auth.Digest += "/database-no-program"
		cell.Auth.ProgramTable = nil
		cell.Reach = cell.Reach.WithProgramTable(nil)
		cell.Auth.Reach = cell.Reach
		return append(cells[:len(cells):len(cells)], cell), nil
	}
	return nil, fmt.Errorf("database program revocation lacks a callable command control")
}

// A delayed observation may reach a narrower audience than the actor who
// opened the database. The original source and target cannot confer a retry.
func runDatabaseOAR(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	cells, err := withRevokedDatabaseProgram(cells)
	if err != nil {
		return err
	}
	queries, err := databaseRecommendations(s.Catalog)
	if err != nil {
		return err
	}
	stops, err := databaseStops(queries)
	if err != nil {
		return err
	}
	err = runCellSweeps(ctx, cells, sum, func(ctx context.Context, _ int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		return observeDatabaseStops(ctx, s, h, cell, stops, part)
	})
	if err != nil {
		return err
	}
	if err := runDatabaseRedirects(ctx, s, h, cells, sum); err != nil {
		return err
	}
	return runPythonDatabaseSettlementOAR(ctx, s, h, cells, sum)
}

// observeDatabaseStops delivers every stop to one recipient.
func observeDatabaseStops(ctx context.Context, s *Stock, h *oarproducers.Harness, cell oarproducers.AuthCell, stops []databaseStopCase, sum *CartesianSummary) error {
	recipient := cell.RefusalRecipient()
	for stopIndex, variant := range stops {
		for _, committed := range []bool{false, true} {
			result := shell.Result{Status: 1, IncompleteEvidence: variant.partial}
			if committed {
				result.Commits = []shell.Commit{{Ordinal: 1, Generation: 42, OperationID: "private-operation"}}
			}
			index := 1
			if committed || variant.partial {
				index = 3
			}
			cause := errors.New("secret-error")
			if variant.required != "" {
				cause = errors.Join(cause, &recordrelations.FilterRequiredError{Relation: recordrelations.Name(variant.relation), Column: variant.required})
			}
			if variant.kind == shell.RecordsNotAvailable && variant.refusal == nil {
				var unavailable error
				if variant.withoutReader {
					_, _, unavailable = new(recordrelations.Readers).ReadRows(ctx, recordrelations.Name(variant.relation), recordrelations.Request{})
				} else if _, denied := workerWithoutSandbox.CanReadObject(variant.relation, false); denied != nil {
					unavailable = denied
				}
				if unavailable == nil {
					return fmt.Errorf("%s: the worker may read this relation", variant.relation)
				}
				cause = errors.Join(cause, unavailable)
			}
			if variant.kind == shell.RecordsCopyRefused {
				cause = errors.Join(cause, &shell.CopyRefusedError{Relations: []string{"messages"}, Target: "saved_notes"})
			}
			if variant.refusal != nil {
				cause = errors.Join(cause, variant.refusal)
			}
			if variant.progress != nil {
				cause = errors.Join(cause, variant.progress)
			}
			if variant.coded != nil {
				cause = errors.Join(cause, variant.coded)
				if _, ok := shell.RecoveryTarget(shell.Kind(cause), cause); !ok {
					return fmt.Errorf("%s: a coded record refusal has no recovery target", variant.coded.RejectCode())
				}
			}
			stop := &shell.StatementError{Index: index, At: shell.Position{Text: "SELECT 1", Line: index, Repeat: index}, Err: cause}
			if committed {
				stop.Resume = &shell.Resume{Position: shell.Position{Text: "BEGIN", Line: 2}, Saved: variant.saved, Lost: shell.ConnectionState{Attachments: true, TempTables: true, Parameters: true, TempRows: variant.lostRows, Functions: []shell.FunctionResult{{Name: "changes", Value: 1}, {Name: "last_insert_rowid", Value: 58}}}}
			}
			rejection := projectpaths.DatabaseStop(variant.kind, stop, result)
			rejection.Data["database_discovery"] = "@db/hidden-label.db"
			rejection.Data["database_relation"] = "hidden_table"
			rejection.Data["database_roots"] = []string{"@db/hidden-label.db"}
			rejection.Data["database_roots_more"] = 11
			if variant.modeDenied {
				rejection.Data[commandsurface.RejectSessionMode] = string(api.SessionModeAgent)
				rejection.Data[commandsurface.RejectModeDenied] = true
			}
			discoverable := !committed || variant.kind.IsRecoverySafe()
			canSave := cell.Mode != api.SessionModeAsk && cell.Auth.Reader.Reachable()[toolcontract.ReachCommandMutation]
			if discoverable && (variant.command != "" || len(variant.roots) > 0 || variant.fallback || variant.kind == shell.RecordsFilterRequired || variant.refusal != nil) {
				rejection.DatabaseRecovery = func(context.Context, string, string) (toolrejection.DatabaseRecovery, bool) {
					if variant.revoked {
						return toolrejection.DatabaseRecovery{}, false
					}
					rec := toolrejection.DatabaseRecovery{Discovery: variant.database(), Relation: variant.relation}
					if variant.fallback {
						rec.Relation = ""
					}
					if canSave && len(variant.roots) > 0 {
						rec.Roots = append([]string(nil), variant.roots...)
						rec.RootsMore = variant.rootsMore
						rec.Save = true
					}
					return rec, true
				}
			}
			args := map[string]any{"command": `sqlite3 "$db/hidden-label.db" 'select secret_row from hidden_table'`}
			rejectionID := fmt.Sprintf("database/%d/%t/%t", stopIndex, committed, canSave)
			obs := h.ObserveRejectedToolOnce(ctx, cell, recipient, rejectionID, "command", args, rejection)
			label := fmt.Sprintf("database/command/%+v/%v/%s", variant, committed, cell.Label)
			want := 0
			if discoverable && !variant.revoked && !variant.fallback && variant.command != "" && cell.Reach.AcceptsField("command", "command") && cell.Reach.ProgramInvocation(ctx, "sqlite3", "-readonly", variant.database(), variant.command) {
				want = 1
				if cell.Reach.Status("command") == toolreach.Loadable {
					want++
				}
			}
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != rejection.Code.String() || len(obs.NextCalls) != want || obs.Historical == "" {
				return fmt.Errorf("%s: incomplete or actionable protected refusal %+v", label, obs)
			}
			expectRoots := canSave && len(variant.roots) > 0 && !variant.revoked && discoverable && cell.Reach.AcceptsField("command", "command") && cell.Reach.ProgramMode("sqlite3", "session")
			if want == 0 && !expectRoots && strings.Contains(obs.Body, variant.database()) {
				return fmt.Errorf("%s: unreached operand exposed", label)
			}
			if variant.fallback && variant.command != "" && strings.Contains(obs.Body, variant.command) {
				return fmt.Errorf("%s: fallback root exposed example query", label)
			}
			if expectRoots {
				if err := checkOrderedRoots(obs.Body, variant.roots, variant.rootsMore); err != nil {
					return fmt.Errorf("%s: %w", label, err)
				}
			} else if len(variant.roots) > 0 {
				for _, operand := range variant.roots {
					if strings.Contains(obs.Body, operand) {
						return fmt.Errorf("%s: unauthorized writable root %s exposed", label, operand)
					}
				}
				if variant.rootsMore > 0 && strings.Contains(obs.Body, strconv.Itoa(variant.rootsMore)) {
					return fmt.Errorf("%s: unauthorized omitted root count %d exposed", label, variant.rootsMore)
				}
			}
			if want == 2 {
				load := obs.NextCalls[0]
				if load.Tool != toolreach.LoaderTool || load.Partial || len(load.Args) != 1 || load.Args["need"] != "command" {
					return fmt.Errorf("%s: wrong managed loader %+v", label, load)
				}
			}
			if want > 0 {
				call := obs.NextCalls[want-1]
				if call.Tool != "command" || call.Partial || len(call.Args) != 1 || call.Program != "sqlite3" || !databaseDiscovery(ctx, call.Args["command"], variant.database(), variant.command) {
					return fmt.Errorf("%s: wrong managed next call %+v", label, obs.NextCalls)
				}
			}
			for _, forbidden := range []string{"private-operation", "secret-error", "hidden-label", "secret_row", "hidden_table"} {
				if strings.Contains(obs.Body, forbidden) {
					return fmt.Errorf("%s: private data in refusal", label)
				}
			}
			sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)

			if cell.Reach.Status("command") == toolreach.Callable && cell.Reach.Status("python") == toolreach.Callable {
				withEffects := func(base *toolrejection.ToolReject, tool string) *toolrejection.ToolReject {
					cp := base.Clone()
					cp.Data["tool"] = tool
					cp.Data["command_execution"] = string(toolcontract.CommandExecutionObserved)
					cp.Data["program_executed_children"] = int64(1)
					if committed {
						cp.Data["program_completed_effects"] = int64(1)
					} else {
						cp.Data["program_completed_effects"] = int64(0)
					}
					if variant.kind == shell.Uncertain {
						cp.Data["program_uncertain_effects"] = int64(1)
					} else {
						cp.Data["program_uncertain_effects"] = int64(0)
					}
					return cp
				}
				cmdID := fmt.Sprintf("database-parity-cmd/%d/%t/%t", stopIndex, committed, canSave)
				cmdObs := h.ObserveRejectedToolOnce(ctx, cell, recipient, cmdID, "command", args, withEffects(rejection, "command"))
				pyID := fmt.Sprintf("database-parity-py/%d/%t/%t", stopIndex, committed, canSave)
				pyArgs := map[string]any{"code": `import sqlite3; sqlite3.connect("$db/hidden-label.db").execute("select secret_row from hidden_table")`}
				pyObs := h.ObserveRejectedToolOnce(ctx, cell, recipient, pyID, "python", pyArgs, withEffects(rejection, "python"))
				pyLabel := fmt.Sprintf("database/python/%+v/%v/%s", variant, committed, cell.Label)
				wantBody := cmdObs.Body
				if cmdObs.Code == policycode.SessionAskModeActive.String() {
					wantBody = strings.ReplaceAll(wantBody, "Agent-mode command call", "Agent-mode python call")
				}
				if pyObs.Kind != cmdObs.Kind || pyObs.Code != cmdObs.Code || pyObs.Body != wantBody {
					return fmt.Errorf("%s: python refusal differs from command:\n--- command (%v %s) ---\n%s\n--- python (%v %s) ---\n%s",
						pyLabel, cmdObs.Kind, cmdObs.Code, cmdObs.Body, pyObs.Kind, pyObs.Code, pyObs.Body)
				}
				sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, pyLabel, pyObs, cell.Auth, cell.Mode, cell.Posture, nil)...)
			}
		}
	}
	return nil
}

func runPythonDatabaseSettlementOAR(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	cases := []struct {
		name       string
		settlement *portablepython.DatabaseSettlement
		fileReport *pythonruntime.SettlementReport
		wantCode   policycode.Code
	}{
		{
			name: "conflict-prepublication",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				Reason:  "stale_generation",
				Objects: []string{"session_notes"},
			},
			wantCode: policycode.CommandDatabaseStopped,
		},
		{
			name:       "file-conflict-before-publication",
			settlement: &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: portablepython.FileConflictReason},
			wantCode:   policycode.CommandDatabaseStopped,
		},
		{
			name:       "file-change-refused",
			settlement: &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: portablepython.FileChangeRefusedReason},
			wantCode:   policycode.CommandDatabaseStopped,
		},
		{
			name: "database-saved-file-changed-by-another",
			settlement: &portablepython.DatabaseSettlement{
				Outcome:      portablepython.DatabaseIncomplete,
				RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 2}},
			},
			fileReport: &pythonruntime.SettlementReport{Failed: []pythonruntime.FailedChange{
				{Target: pythonruntime.CanonicalTarget{RelPath: "out.txt"}, Reason: pythonruntime.FileChangeConflict},
				{Target: pythonruntime.CanonicalTarget{RelPath: "copy.txt"}, Reason: pythonruntime.FileChangeDependent},
			}},
			wantCode: policycode.CommandChangesIncomplete,
		},
		{
			name: "database-waits",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseDecided,
				RootOutcomes: []portablepython.DatabaseRootOutcome{
					{Root: "root1.db", Outcome: portablepython.DatabasePublished, Generation: 2},
					{Root: "root2.db", Outcome: portablepython.DatabaseDecided},
				},
			},
			fileReport: &pythonruntime.SettlementReport{Waiting: []pythonruntime.CanonicalTarget{{RelPath: "out.txt"}}},
			wantCode:   policycode.CommandChangesIncomplete,
		},
		{
			name: "nothing-saved",
			settlement: &portablepython.DatabaseSettlement{
				Outcome:      portablepython.DatabaseIncomplete,
				RootOutcomes: []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabaseIncomplete}},
			},
			fileReport: &pythonruntime.SettlementReport{Failed: []pythonruntime.FailedChange{
				{Target: pythonruntime.CanonicalTarget{RelPath: "out.txt"}, Reason: pythonruntime.FileChangeUnresolved},
			}},
			wantCode: policycode.CommandChangesIncomplete,
		},
		{
			name: "discarded",
			settlement: &portablepython.DatabaseSettlement{
				Outcome:             portablepython.DatabaseDiscarded,
				DiscardedStatements: 2,
			},
			wantCode: policycode.CommandDatabaseStopped,
		},
		{
			name: "resource-limit",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				Reason:  string(shell.BudgetExceeded),
			},
			wantCode: policycode.CommandDatabaseStopped,
		},
		{
			name: "recovery",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				Reason:  string(shell.Recovery),
			},
			wantCode: policycode.CommandDatabaseStateUnverified,
		},
		{
			name: "shape-nullable-key",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				Code:    policycode.CommandDatabaseShapeUnsupported,
				Reason:  string(shell.ShapeNullableKey),
				Objects: []string{"session_notes"},
			},
			wantCode: policycode.CommandDatabaseShapeUnsupported,
		},
		{
			name: "shape-without-rowid",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				Code:    policycode.CommandDatabaseShapeUnsupported,
				Reason:  string(shell.ShapeWithoutRowIDSchemaChange),
				Objects: []string{"kv"},
			},
			wantCode: policycode.CommandDatabaseShapeUnsupported,
		},
		{
			name: "shape-generic",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				Code:    policycode.CommandDatabaseShapeUnsupported,
			},
			wantCode: policycode.CommandDatabaseShapeUnsupported,
		},
	}
	return runCellSweeps(ctx, cells, sum, func(ctx context.Context, _ int, cell oarproducers.AuthCell, sum *CartesianSummary) error {
		recipient := cell.RefusalRecipient()
		for _, tc := range cases {
			rejection := toolhost.PythonChangesStop(tc.settlement, tc.fileReport)
			if rejection == nil {
				return fmt.Errorf("python settlement %s: no rejection, want %s", tc.name, tc.wantCode)
			}
			if rejection.Code != tc.wantCode {
				return fmt.Errorf("python settlement %s: got %s, want %s", tc.name, rejection.Code, tc.wantCode)
			}
			obs := h.ObserveRejectedToolOnce(ctx, cell, recipient, "python-database-settlement/"+tc.name, "python", map[string]any{"code": "db.commit()"}, rejection)
			label := fmt.Sprintf("python-database-settlement/%s/%s", tc.name, cell.Label)
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != tc.wantCode.String() || obs.Historical == "" {
				return fmt.Errorf("%s: unexpected refusal delivery %+v", label, obs)
			}
			// The program already ran, so any offered call would repeat it or
			// act on a state it no longer describes.
			if len(obs.NextCalls) != 0 {
				return fmt.Errorf("%s: a settled program must not offer calls %+v", label, obs.NextCalls)
			}
			sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
		}
		return nil
	})
}

// Use the same recovery queries for route checks and schema execution.
// Dynamic record examples come from the record catalog and the refusal data.
func databaseRecommendations(catalog *extpacks.EffectiveCatalog) (map[string][]string, error) {
	queries := make(map[string][]string)
	for _, id := range catalog.LoadedUnitIDs() {
		if extpacks.KindRootForUnitID(id) != extpacks.NextStepsKindRoot {
			continue
		}
		content, _, ok := catalog.UnitContent(id)
		if !ok {
			return nil, fmt.Errorf("missing next steps for %s", id)
		}
		ns, err := oar.DecodeNextSteps(content)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", id, err)
		}
		queries[id] = sqliteQueries(ns.Steps)
	}
	for _, code := range []policycode.Code{policycode.ScanNotFound, policycode.ScanPassNotFound} {
		if len(queries[extpacks.NextStepsUnitID(code.String())]) != 1 {
			return nil, fmt.Errorf("%s needs one database recovery query", code)
		}
	}
	return queries, nil
}

func sqliteQueries(steps []oar.NextStep) []string {
	var queries []string
	for _, step := range steps {
		if step.Complete && len(step.Program) > 1 && step.Program[0] == "sqlite3" {
			for i, word := range step.Program[1:] {
				if slices.Contains(step.Operands, i+1) || strings.HasPrefix(word, "-") || strings.HasPrefix(word, ".") || strings.Contains(word, "{{") {
					continue
				}
				queries = append(queries, word)
			}
		}
		queries = append(queries, sqliteQueries(step.Or)...)
	}
	return queries
}

// workerWithoutSandbox is refused a relation for each reason a worker can have:
// a kind its profile withholds, and rows only the coordinator or a reviewer has.
var workerWithoutSandbox = recordrelations.Reach{
	Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true, recordrelations.ReviewKind: true},
	Topology: recordrelations.Topology{IsWorker: true},
}

type databaseStopCase struct {
	kind              shell.ErrorKind
	relation, command string
	revoked, partial  bool
	saved, lostRows   bool
	// withoutReader has the read fail because nothing answers for the relation.
	withoutReader bool
	// required is the value a record read lacked.
	required string
	// coded is what a record relation refused the read with.
	coded   recordrelations.CodedError
	refusal error
	// modeDenied has the call keep the Ask mode that it started in.
	modeDenied bool
	// progress is how far a read came, or the limit that ended it. No recovery
	// follows from it.
	progress error
	// fallback simulates a recovery projection that fell back to another root
	// (Discovery set, Relation cleared).
	fallback bool
	// roots and rootsMore simulate writable root projections for RecordsReadOnly.
	roots     []string
	rootsMore int
}

// database is the word of the database that serves the case's relation.
func (c databaseStopCase) database() string {
	if rel, ok := recordrelations.Lookup(c.relation); ok && rel.Database == recordrelations.RecordsDatabase {
		return recordrelations.QuotedOperand("db", recordrelations.RecordsName)
	}
	return visibleDatabase
}

func databaseStops(queries map[string][]string) ([]databaseStopCase, error) {
	listScansQuery := queries[extpacks.NextStepsUnitID(policycode.ScanNotFound.String())][0]
	listPassesQuery := queries[extpacks.NextStepsUnitID(policycode.ScanPassNotFound.String())][0]
	missingScan := &scan.DrilldownReject{Code: policycode.ScanNotFound}
	missingPass := &scan.DrilldownReject{Code: policycode.ScanPassNotFound}
	unknownVersion := &sourcerelations.VersionError{Path: "src/server.go", Version: "v_unknown"}
	versions, _ := unknownVersion.RejectData()["records_example"].(string)
	cases := []databaseStopCase{
		{kind: shell.UnknownObject, command: ".tables"},
		{kind: shell.UnknownObject, relation: "calls", command: ".schema calls"},
		{kind: shell.UnknownObject, relation: "calls", command: ".schema calls", revoked: true},
		{kind: shell.UnknownObject, partial: true},
		{kind: shell.Execution, saved: true},
		{kind: shell.Execution, lostRows: true},
		{kind: shell.Execution, saved: true, lostRows: true},
		{kind: shell.RecordsNotAvailable, relation: "processes", command: ".tables"},
		{kind: shell.RecordsNotAvailable, relation: "workflows", command: ".tables"},
		{kind: shell.RecordsNotAvailable, relation: "review_subjects", command: ".tables"},
		{kind: shell.RecordsNotAvailable, relation: "endpoint_readiness", command: ".tables", withoutReader: true},
		{kind: shell.RecordsCoded, coded: missingScan, command: listScansQuery},
		{kind: shell.RecordsCoded, coded: missingScan, command: listScansQuery, revoked: true},
		{kind: shell.RecordsCoded, coded: missingPass, command: listPassesQuery},
		{kind: shell.RecordsCoded, coded: missingPass, command: listPassesQuery, revoked: true},
		{kind: shell.RecordsCoded, coded: unknownVersion, relation: string(recordrelations.SourceChanges), command: versions},
		{kind: shell.RecordsCoded, coded: unknownVersion, relation: string(recordrelations.SourceChanges), command: versions, fallback: true},
		{kind: shell.RecordsCoded, coded: &sourcerelations.VersionError{Path: "src/server.go", Version: "v_old", Lost: true}, relation: string(recordrelations.SourceChanges), command: versions, revoked: true},
	}
	for _, kind := range slices.Concat(shell.ErrorKindStoppedValues(), shell.ErrorKindStateUnverifiedValues(), []shell.ErrorKind{shell.UnknownName, shell.RecordsReadOnly, shell.RecordsCopyRefused}) {
		cases = append(cases, databaseStopCase{kind: kind})
	}
	capped := make([]string, toolrejection.DatabaseVisibleCap)
	for i := range capped {
		if i == 0 {
			capped[i] = visibleDatabase
		} else {
			capped[i] = recordrelations.QuotedOperand("db", fmt.Sprintf("visible-%d.db", i))
		}
	}
	cases = append(cases,
		databaseStopCase{kind: shell.RecordsReadOnly, roots: []string{visibleDatabase}},
		databaseStopCase{kind: shell.RecordsReadOnly, roots: capped, rootsMore: 7},
		databaseStopCase{kind: shell.RecordsReadOnly, roots: []string{visibleDatabase}, revoked: true},
	)
	limit := errors.New("limit")
	cases = append(cases,
		databaseStopCase{kind: shell.BudgetExceeded, progress: &recordrelations.WorkLimitError{Relation: recordrelations.SourceChanges, NarrowBy: []string{"path"}, Err: limit}},
		databaseStopCase{kind: shell.BudgetExceeded, progress: &recordrelations.WorkLimitError{Relation: recordrelations.SourceChanges, NarrowBy: []string{"path", "version"}, Err: limit}},
		databaseStopCase{kind: shell.Filling, progress: &relation.Filling{Read: 1, Total: 3}},
	)
	cases = append(cases, sqlFaultStates()...)
	records, err := recordsStops()
	if err != nil {
		return nil, err
	}
	refused, err := relationRefusals()
	return slices.Concat(cases, records, refused), err
}

// sqlFaultStates are the states of a statement that SQLite does not compile. A
// statement with a secret has no place, and only one that ends early or has an
// error of use has an open bracket or a name.
func sqlFaultStates() []databaseStopCase {
	at, bracket := shell.Place{Line: 3, Column: 14}, &shell.Place{Line: 2, Column: 5}
	var out []databaseStopCase
	for _, fault := range []*shell.SQLFaultError{
		{Kind: shell.SQLEnded}, {Kind: shell.SQLEnded, At: at, Before: "VALUES (1"},
		{Kind: shell.SQLEnded, At: at, Before: "VALUES (1", Bracket: bracket},
		{Kind: shell.SQLQuoteOpen}, {Kind: shell.SQLQuoteOpen, At: at, Text: "'it", Before: "VALUES ("},
		{Kind: shell.SQLUnexpected}, {Kind: shell.SQLUnexpected, At: at, Text: "FORM"}, {Kind: shell.SQLUnexpected, At: at, Text: "FORM", Before: "SELECT a b"},
	} {
		out = append(out, databaseStopCase{kind: shell.Syntax, progress: fault})
	}
	for _, wrong := range []*shell.ParameterError{
		{Parameters: 2, Values: 1}, {Parameters: 1, Values: 1, Missing: ":name"},
		{Parameters: 1, Values: 1, Missing: "?", OtherForm: true}, {Missing: "?1", Unsupported: true},
	} {
		out = append(out, databaseStopCase{kind: shell.Syntax, progress: wrong})
	}
	for _, kind := range []shell.SQLFaultKind{shell.SQLNameUnresolved, shell.SQLFunctionRefused, shell.SQLPartRefused} {
		out = append(out, databaseStopCase{kind: shell.UnknownObject, progress: &shell.SQLFaultError{Kind: kind}},
			databaseStopCase{kind: shell.UnknownObject, progress: &shell.SQLFaultError{Kind: kind, At: at, Text: "titel", Before: "SELECT"}})
	}
	columns := []string{"landings.landing_id", "landings.outcome"}
	for _, fault := range []*shell.SQLFaultError{
		{Kind: shell.SQLNameUnresolved, At: at, Text: "landed_at", Columns: columns},
		{Kind: shell.SQLNameUnresolved, At: at, Text: "landed_at", Columns: columns, ColumnsMore: 3},
		{Kind: shell.SQLColumnMissing, Table: "plan", Column: "titel", Columns: []string{"plan.item_id", "plan.title"}},
		{Kind: shell.SQLColumnMissing, Table: "plan", Column: "titel", Columns: []string{"plan.item_id", "plan.title"}, ColumnsMore: 3},
		{Kind: shell.SQLTableMissing, Table: "source_files", HeldBy: recordrelations.RootDatabase},
		{Kind: shell.SQLTableMissing, Table: "workers", HeldBy: recordrelations.RecordsDatabase},
	} {
		out = append(out, databaseStopCase{kind: shell.UnknownObject, progress: fault})
	}
	return append(out,
		databaseStopCase{kind: shell.UnknownObject, progress: &shell.SQLFaultError{Kind: shell.SQLTableMissing, Table: "notez"}},
		databaseStopCase{kind: shell.UnknownObject, progress: &shell.SQLFaultError{Kind: shell.SQLColumnMissing, Table: "notes", Column: "titel"}},
		databaseStopCase{kind: shell.Admission, progress: shell.CheckCanRun(context.Background(), []string{"sqlite3", "-readonly", recordrelations.RecordsName, "SELECT load_extension('x') FROM plan"}, recordrelations.Reach{}, shell.TurnWrites{})})
}

// relationRefusals refuses writes of a record relation for every reason that the
// host declares, with the relation known and unknown. No recovery supplies the
// name.
func relationRefusals() ([]databaseStopCase, error) {
	reasons, err := enumvalues.Of[recordrelations.WriteRefusalReason]()
	if err != nil {
		return nil, err
	}
	reasons = append(reasons, recordcommits.ReasonStopped)
	var cases []databaseStopCase
	for _, name := range []recordrelations.Name{recordrelations.Workers, ""} {
		cases = append(cases, databaseStopCase{kind: shell.DatabaseHostOwned, relation: string(name), refusal: &recordrelations.HostOwnedError{Table: string(name), Column: "round"}})
		explained := map[string]bool{}
		for _, reason := range reasons {
			if reason == recordrelations.ReasonHostOwnedColumn {
				continue
			}
			invalid := &recordrelations.RequestInvalidError{Table: string(name), Reason: string(reason)}
			fact, err := refusalFact(invalid)
			if err != nil {
				return nil, err
			}
			if explained[fact] {
				continue
			}
			explained[fact] = true
			if name != "" {
				invalid.RowID, invalid.Accepts = "row-7", []string{"`INSERT`", "`DELETE`"}
			}
			refused := databaseStopCase{kind: shell.PlanInvalid, relation: string(name), refusal: invalid}
			cases = append(cases, refused)
			if reason == recordrelations.ReasonReadOnlyMode {
				refused.modeDenied = true
				cases = append(cases, refused)
			}
		}
	}
	// The plan refuses for reasons of its own.
	planReasons, err := enumvalues.Of[progress.WriteRefusalReason]()
	if err != nil {
		return nil, err
	}
	for _, reason := range planReasons {
		name := recordrelations.Plan
		if reason == progress.WriteCheckInvalid {
			name = recordrelations.PlanChecks
		}
		for _, row := range []string{"", "7"} {
			invalid := &recordrelations.RequestInvalidError{Table: string(name), Reason: string(reason), RowID: row, Accepts: []string{"`INSERT`", "`UPDATE (label, state, position)`"}}
			if _, err := refusalFact(invalid); err != nil {
				return nil, err
			}
			cases = append(cases, databaseStopCase{kind: shell.PlanInvalid, relation: string(name), refusal: invalid})
		}
	}
	return cases, nil
}

// refusalFact is the one fact by which the host explains a refused change.
func refusalFact(refused *recordrelations.RequestInvalidError) (string, error) {
	var facts []string
	for name := range projectpaths.DatabaseStop(shell.PlanInvalid, refused, shell.Result{}).Data {
		if strings.HasPrefix(name, "change_") {
			facts = append(facts, name)
		}
	}
	if len(facts) != 1 {
		return "", fmt.Errorf("a change refused for %q is explained by %q, want one fact", refused.Reason, facts)
	}
	return facts[0], nil
}

// recordsStops takes from the record catalog one required value with its
// host-built example, the same value after the grant is revoked, and one
// table-valued argument of a relation without an example.
func recordsStops() ([]databaseStopCase, error) {
	catalog, err := recordrelations.Load()
	if err != nil {
		return nil, err
	}
	var required, argument *databaseStopCase
	for _, name := range catalog.Names() {
		rel, ok := recordrelations.Lookup(string(name))
		if !ok {
			return nil, fmt.Errorf("record relation %s is not compiled", name)
		}
		if required == nil && len(rel.Requires) > 0 {
			required = &databaseStopCase{kind: shell.RecordsFilterRequired, relation: string(name), command: rel.Example(), required: rel.Requires[0].Column}
		}
		for _, arg := range rel.Arguments {
			if argument == nil && rel.Example() == "" {
				argument = &databaseStopCase{kind: shell.RecordsFilterRequired, relation: string(name), required: arg}
			}
		}
	}
	if required == nil || argument == nil {
		return nil, errors.New("record catalog lacks a required value or an argument of a relation without an example")
	}
	revoked := *required
	revoked.revoked = true
	fallback := *required
	fallback.fallback = true
	return []databaseStopCase{*required, revoked, fallback, *argument}, nil
}

// Reparse the actual delivered command. Quoting may change, but the recipient
// must see exactly one read-only invocation with literal words and no redirects.
// visibleDatabase is the database word the standing prompt teaches, from its
// single owner.
var visibleDatabase = recordrelations.QuotedOperand("db", "visible.db")

// databaseDiscovery reports whether raw is one read-only inspection of the
// database, spelled with the standing prompt's operand.
func databaseDiscovery(ctx context.Context, raw any, database, tail string) bool {
	text, ok := raw.(string)
	if !ok || text != "sqlite3 -readonly "+database+" "+toolreach.QuoteProgram([]string{tail}) {
		return false
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return false
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return false
	}
	program, err := commandsurface.ParseAdmitted(ctx, memory, []byte(text), commandsurface.ParseOptions{})
	if err != nil {
		return false
	}
	defer program.Close()
	snapshot, err := program.SnapshotWithMemory(ctx, memory)
	if err != nil {
		return false
	}
	defer snapshot.Close()
	if len(snapshot.Plan.Statements) != 1 {
		return false
	}
	statement := snapshot.Plan.Statements[0]
	call, ok := statement.Command.(commandsurface.SimpleCommand)
	return ok && len(call.Assignments) == 0 && !statement.Negated && !statement.Background && len(statement.Redirects) == 0 && len(call.Words) == 4
}

// checkOrderedRoots verifies that every authorized writable operand appears in
// order, followed by the exact omitted count when capped, independently of
// surrounding sentence wording.
func checkOrderedRoots(body string, roots []string, more int) error {
	pos := 0
	for _, operand := range roots {
		idx := strings.Index(body[pos:], operand)
		if idx < 0 {
			return fmt.Errorf("missing writable root %s in order", operand)
		}
		pos += idx + len(operand)
	}
	if more > 0 && !strings.Contains(body[pos:], strconv.Itoa(more)) {
		return fmt.Errorf("missing omitted writable root count %d", more)
	}
	return nil
}
