package promptrender

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// A delayed observation may reach a narrower audience than the actor who
// opened the database. The original source and target cannot confer a retry.
func runDatabaseOAR(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	// A command schema may still be offered while its program authority is
	// gone. The current view can be valid without authorizing even .tables.
	denied := false
	for _, cell := range cells {
		if !cell.IsBoundary || cell.Reach.Status("command") != toolreach.Callable || !cell.Reach.AcceptsField("command", "command") {
			continue
		}
		cell.Label += "/database-no-program"
		cell.Auth.Digest += "/database-no-program"
		cell.Auth.ProgramTable = nil
		cell.Reach = cell.Reach.WithProgramTable(nil)
		cell.Auth.Reach = cell.Reach
		cells = append(cells[:len(cells):len(cells)], cell)
		denied = true
		break
	}
	if !denied {
		return fmt.Errorf("database program revocation lacks a callable command control")
	}
	for _, cell := range cells {
		for _, variant := range databaseStops() {
			tools := []string{"command"}
			if cell.IsBoundary && variant.command != "" {
				tools = append(tools, "verify")
			}
			for _, tool := range tools {
				for _, committed := range []bool{false, true} {
					result := shell.Result{Status: 1, IncompleteEvidence: variant.partial}
					if committed {
						result.Commits = []shell.Commit{{Ordinal: 1, Generation: 42, OperationID: "private-operation"}}
					}
					index := 1
					if committed || variant.partial {
						index = 3
					}
					rejection := toolhost.DatabaseStop(variant.kind, &shell.StatementError{Index: index, Err: errors.New("secret-error")}, result)
					rejection.Data["database_discovery"] = "@db/hidden-label.db"
					rejection.Data["database_relation"] = "hidden_table"
					if variant.command != "" && !committed {
						rejection.DatabaseDiscovery = func(context.Context, string, string) (string, string) {
							if variant.revoked {
								return "", ""
							}
							return visibleDatabase, variant.relation
						}
					}
					args := map[string]any{"command": `sqlite3 "$db/hidden-label.db" 'select secret_row from hidden_table'`}
					obs := h.ObserveRejectedTool(ctx, cell, tool, args, rejection)
					label := fmt.Sprintf("database/%s/%+v/%v/%s", tool, variant, committed, cell.Label)
					want := 0
					if !committed && !variant.revoked && variant.command != "" && cell.Reach.AcceptsField("command", "command") && cell.Reach.ProgramInvocation(ctx, "sqlite3", "-readonly", visibleDatabase, variant.command) {
						want = 1
						if cell.Reach.Status("command") == toolreach.Loadable {
							want++
						}
					}
					if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != rejection.Code.String() || len(obs.NextCalls) != want || obs.Historical == "" {
						return fmt.Errorf("%s: incomplete or actionable protected refusal %+v", label, obs)
					}
					if want == 0 && strings.Contains(obs.Body, "visible.db") {
						return fmt.Errorf("%s: unreached operand exposed", label)
					}
					if want == 2 {
						load := obs.NextCalls[0]
						if load.Tool != toolreach.LoaderTool || load.Partial || len(load.Args) != 1 || load.Args["need"] != "command" {
							return fmt.Errorf("%s: wrong managed loader %+v", label, load)
						}
					}
					if want > 0 {
						call := obs.NextCalls[want-1]
						if call.Tool != "command" || call.Partial || len(call.Args) != 1 || call.Program != "sqlite3" || !databaseDiscovery(ctx, call.Args["command"], variant.command) {
							return fmt.Errorf("%s: wrong managed next call %+v", label, obs.NextCalls)
						}
					}
					for _, forbidden := range []string{"private-operation", "secret-error", "hidden-label", "secret_row", "hidden_table"} {
						if strings.Contains(obs.Body, forbidden) {
							return fmt.Errorf("%s: private data in refusal", label)
						}
					}
					sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
				}
			}
		}
	}
	if err := runEditRequestOAR(ctx, s, h, cells, sum); err != nil {
		return err
	}
	return runPythonDatabaseSettlementOAR(ctx, s, h, cells, sum)
}

// A refused edit request names the plan to read. No call is offered, because
// the request has to be written again from what the source says now.
func runEditRequestOAR(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	outcomes := []shell.IntentOutcomeError{
		{PlanID: "plan-1", State: "refused", Reason: "stale_source:source.go", MovedSources: []string{"source.go"}},
		{PlanID: "plan-1", State: "failed", Reason: "source_changed"},
		{PlanID: "plan-1", State: "refused", Reason: "unsafe_rename"},
		{PlanID: "plan-1", State: "refused", Reason: "plan_already_applied"},
		{PlanID: "plan-1", State: "failed", Reason: "no_publication"},
		{State: "refused", Reason: "invalid_plan"},
		{State: "refused", Reason: "no_plan_matched"},
		{State: "refused", Reason: "no_target_matched"},
	}
	for _, cell := range cells {
		for _, outcome := range outcomes {
			for _, committed := range []bool{false, true} {
				var result shell.Result
				if committed {
					result.Commits = []shell.Commit{{Ordinal: 1, Generation: 42}}
				}
				rejection := toolhost.DatabaseStop(shell.Kind(&outcome), &outcome, result)
				obs := h.ObserveRejectedTool(ctx, cell, "command", map[string]any{"command": `sqlite3 "$db/root.db" "INSERT INTO rename_requests SELECT 1"`}, rejection)
				label := fmt.Sprintf("edit-request/%s/%s/%v/%s", outcome.State, outcome.Reason, committed, cell.Label)
				if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != policycode.CommandEditRequestRefused.String() || obs.Historical == "" || len(obs.NextCalls) != 0 {
					return fmt.Errorf("%s: unexpected refusal delivery %+v", label, obs)
				}
				sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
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
			name: "conflict-after-prior-commit",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				Reason:  "stale_generation",
				Objects: []string{"session_notes"},
				RootOutcomes: []portablepython.DatabaseRootOutcome{
					{Root: "root1.db", Outcome: portablepython.DatabasePublished, Generation: 2},
					{Root: "root2.db", Outcome: portablepython.DatabaseRefused, Reason: "stale_generation"},
				},
			},
			wantCode: policycode.CommandDatabaseStopped,
		},
		{
			name: "partial-settlement-db-and-restore",
			settlement: &portablepython.DatabaseSettlement{
				Outcome:          portablepython.DatabasePartialSettlement,
				OverlayPending:   true,
				RestoreAvailable: true,
				CommittedSteps:   []string{"root:main"},
				RootOutcomes: []portablepython.DatabaseRootOutcome{
					{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 2},
				},
			},
			wantCode: policycode.CommandDatabaseStopped,
		},
		{
			name: "partial-settlement-files-only",
			settlement: &portablepython.DatabaseSettlement{
				Outcome:        portablepython.DatabasePartialSettlement,
				CommittedSteps: []string{"file:out.txt"},
			},
			fileReport: &pythonruntime.SettlementReport{
				Published: []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "out.txt"}}},
			},
			wantCode: policycode.CommandDatabaseStopped,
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
			name: "review-pending",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				Reason:  string(shell.ReviewDenied),
				RootOutcomes: []portablepython.DatabaseRootOutcome{
					{Root: "root.db", Outcome: portablepython.DatabaseRefused, Reason: string(shell.ReviewDenied), Review: &shell.StagedReviewRecord{Decision: shell.ReviewDecisionPending}},
				},
			},
			wantCode: policycode.CommandDatabaseStopped,
		},
		{
			name: "review-denied",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				Reason:  string(shell.ReviewDenied),
				RootOutcomes: []portablepython.DatabaseRootOutcome{
					{Root: "root.db", Outcome: portablepython.DatabaseRefused, Reason: string(shell.ReviewDenied), Review: &shell.StagedReviewRecord{Decision: shell.ReviewDecisionDenied}},
				},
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
			name: "interrupted",
			settlement: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseInterrupted,
				RootOutcomes: []portablepython.DatabaseRootOutcome{
					{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 2},
				},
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
	for _, cell := range cells {
		for _, tc := range cases {
			rejection := toolhost.PythonDatabaseSettlementStop(tc.settlement, tc.fileReport)
			if rejection == nil {
				return fmt.Errorf("python settlement %s: no rejection, want %s", tc.name, tc.wantCode)
			}
			if rejection.Code != tc.wantCode {
				return fmt.Errorf("python settlement %s: got %s, want %s", tc.name, rejection.Code, tc.wantCode)
			}
			obs := h.ObserveRejectedTool(ctx, cell, "python", map[string]any{"code": "db.commit()"}, rejection)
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
	}
	return nil
}

type databaseStopCase struct {
	kind              shell.ErrorKind
	relation, command string
	revoked, partial  bool
}

func databaseStops() []databaseStopCase {
	cases := []databaseStopCase{
		{kind: shell.UnknownObject, command: ".tables"},
		{kind: shell.UnknownObject, relation: "calls", command: ".schema calls"},
		{kind: shell.UnknownObject, relation: "calls", command: ".schema calls", revoked: true},
		{kind: shell.UnknownObject, partial: true},
	}
	for _, kind := range []shell.ErrorKind{shell.ReadOnly, shell.Unsupported, shell.Syntax, shell.UnknownName, shell.Missing, shell.Stale, shell.Uncertain, shell.ReviewDenied, shell.Recovery, shell.AlreadyPublished, shell.Admission, shell.Execution, shell.Interrupted, shell.BudgetExceeded} {
		cases = append(cases, databaseStopCase{kind: kind})
	}
	return cases
}

// Reparse the actual delivered command. Quoting may change, but the recipient
// must see exactly one read-only invocation with literal words and no redirects.
// visibleDatabase is the database word the standing prompt teaches, from its
// single owner.
var visibleDatabase = workspace.QuotedOperand("db", "visible.db")

// databaseDiscovery reports whether raw is one read-only inspection of the
// visible database, spelled with the standing prompt's operand.
func databaseDiscovery(ctx context.Context, raw any, tail string) bool {
	text, ok := raw.(string)
	if !ok || text != "sqlite3 -readonly "+visibleDatabase+" "+toolreach.QuoteProgram([]string{tail}) {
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
