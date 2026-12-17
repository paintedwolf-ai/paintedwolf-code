package promptrender

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	stops, err := databaseStops()
	if err != nil {
		return err
	}
	for _, cell := range cells {
		for _, variant := range stops {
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
					cause := errors.New("secret-error")
					if variant.required != "" {
						cause = errors.Join(cause, &recordrelations.FilterRequiredError{Relation: recordrelations.Name(variant.relation), Column: variant.required})
					}
					rejection := toolhost.DatabaseStop(variant.kind, &shell.StatementError{Index: index, Err: cause}, result)
					rejection.Data["database_discovery"] = "@db/hidden-label.db"
					rejection.Data["database_relation"] = "hidden_table"
					// A record read that lacked a value is discoverable after commits too:
					// the next step only reads.
					discoverable := !committed || variant.kind == shell.RecordsFilterRequired
					if discoverable && (variant.command != "" || variant.kind == shell.RecordsFilterRequired) {
						rejection.DatabaseDiscovery = func(context.Context, string, string) (string, string) {
							if variant.revoked {
								return "", ""
							}
							return "@db/visible.db", variant.relation
						}
					}
					args := map[string]any{"command": `sqlite3 "$db/hidden-label.db" 'select secret_row from hidden_table'`}
					obs := h.ObserveRejectedTool(ctx, cell, tool, args, rejection)
					label := fmt.Sprintf("database/%s/%+v/%v/%s", tool, variant, committed, cell.Label)
					want := 0
					if discoverable && !variant.revoked && variant.command != "" && cell.Reach.AcceptsField("command", "command") && cell.Reach.ProgramInvocation(ctx, "sqlite3", "-readonly", "@db/visible.db", variant.command) {
						want = 1
						if cell.Reach.Status("command") == toolreach.Loadable {
							want++
						}
					}
					if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != rejection.Code || len(obs.NextCalls) != want || obs.Historical == "" {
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
	return nil
}

type databaseStopCase struct {
	kind              shell.ErrorKind
	relation, command string
	revoked, partial  bool
	// required is the value a record read lacked.
	required string
}

func databaseStops() ([]databaseStopCase, error) {
	cases := []databaseStopCase{
		{kind: shell.UnknownObject, command: ".tables"},
		{kind: shell.UnknownObject, relation: "calls", command: ".schema calls"},
		{kind: shell.UnknownObject, relation: "calls", command: ".schema calls", revoked: true},
		{kind: shell.UnknownObject, partial: true},
	}
	for _, kind := range []shell.ErrorKind{shell.ReadOnly, shell.Unsupported, shell.Syntax, shell.Missing, shell.Stale, shell.Uncertain, shell.ReviewDenied, shell.Recovery, shell.AlreadyPublished, shell.Admission, shell.Execution, shell.Interrupted, shell.BudgetExceeded, shell.RecordsReadOnly} {
		cases = append(cases, databaseStopCase{kind: kind})
	}
	records, err := recordsStops()
	return append(cases, records...), err
}

// recordsStops takes from the record catalog one required value with its
// host-built example, the same value after the grant is revoked, and one
// table-valued argument that no example supplies.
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
			if argument == nil && !slices.ContainsFunc(rel.Requires, func(q recordrelations.Require) bool { return q.Column == arg }) {
				argument = &databaseStopCase{kind: shell.RecordsFilterRequired, relation: string(name), required: arg}
			}
		}
	}
	if required == nil || argument == nil {
		return nil, errors.New("record catalog lacks a required value or an argument without one")
	}
	revoked := *required
	revoked.revoked = true
	return []databaseStopCase{*required, revoked, *argument}, nil
}

// Reparse the actual delivered command. Quoting may change, but the recipient
// must see exactly one read-only invocation with literal words and no redirects.
func databaseDiscovery(ctx context.Context, raw any, tail string) bool {
	text, ok := raw.(string)
	if !ok {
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
	want := []string{"sqlite3", "-readonly", "@db/visible.db", tail}
	if !ok || len(call.Assignments) != 0 || statement.Negated || statement.Background || len(statement.Redirects) != 0 || len(call.Words) != len(want) {
		return false
	}
	for i, word := range call.Words {
		if value, ok := commandsurface.StaticWordText(word); !ok || value != want[i] {
			return false
		}
	}
	return true
}
