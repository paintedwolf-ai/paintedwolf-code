package invocation

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// databaseCommand is the only command that records what its statements read.
const databaseCommand = "sqlite3"

// maxGroupReads bounds the distinct reads compared for one repeated operation.
const maxGroupReads = 32

// groupStatements is what the settled executions of one operation did.
type groupStatements struct {
	reads []api.CommandDatabaseStatement
	asked []api.CommandDatabaseWrite
	// known is false when a settled execution completed no statement or asked
	// for no change, and when there are too many to compare.
	known bool
	// changed is true when an execution had an effect, or may have had one.
	changed bool
}

// readGroupStatements reads what every settled execution of the group did. One
// that still runs says nothing yet, so it does not take a known name away.
func readGroupStatements(ctx context.Context, tx *sql.Tx, program string, receipt api.CommandExecutionReceipt, g activityGroup) (out groupStatements, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT statements_json,count(*),max(effect_certainty<>'none') FROM invocation_program_executions WHERE program_id=? AND node_id=? AND operation_id=? AND scope_json=? AND settled_at IS NOT NULL GROUP BY statements_json LIMIT ?`,
		program, receipt.NodeID, g.input.operation, g.input.scope, maxGroupReads+1)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	complete, count := true, 0
	for rows.Next() {
		var encoded string
		var executions int
		var changed bool
		if err := rows.Scan(&encoded, &executions, &changed); err != nil {
			return out, err
		}
		out.changed = out.changed || changed
		reads, err := toolcontract.DecodeDatabaseReads(encoded)
		if err != nil {
			return out, err
		}
		count++
		if reads == nil || count > maxGroupReads || reads.Omitted > 0 || len(reads.Statements)+len(reads.Writes) == 0 {
			complete = false
			continue
		}
		out.reads = append(out.reads, reads.Statements...)
		for _, write := range reads.Writes {
			out.asked = append(out.asked, api.CommandDatabaseWrite{Operation: write.Operation, Rows: write.Rows * executions})
		}
	}
	out.known = complete && count > 0
	return out, rows.Err()
}

// databaseRule names an operation on one of the host's databases by what its
// statements asked for. Before that is known, the database names it.
func databaseRule(database recordrelations.Database, statements groupStatements) activityRule {
	rule := func(step recordrelations.StepLabel, phase api.CommandActivityPhase) activityRule {
		return activityRule{role: nativemanifest.ActivityRolePrimary, group: step.Group, label: step.Label, phase: phase, headlineTier: 1, database: true}
	}
	switch {
	case !statements.known:
		return rule(recordrelations.UseLabel(database), api.CommandActivityPhaseExecute)
	case len(statements.asked) > 0 || statements.changed:
		return rule(recordrelations.ChangeLabel(database, statements.asked), api.CommandActivityPhaseExecute)
	}
	var relations []string
	other := false
	for _, stmt := range statements.reads {
		relations = append(relations, stmt.Relations...)
		other = other || stmt.OtherTables
	}
	switch {
	case other:
		relations = nil
	case len(relations) == 0:
		return rule(recordrelations.UseLabel(database), api.CommandActivityPhaseExecute)
	}
	return rule(recordrelations.ReadLabel(database, relations), api.CommandActivityPhaseInspect)
}

// recordsFound is the number one statement states, or nil. A partial read
// states none, because its count is not how many there are.
func recordsFound(statements []api.CommandDatabaseStatement) *api.ActionFact {
	if len(statements) != 1 || len(statements[0].Relations) != 1 || toolcontract.PartialRead(statements[0]) {
		return nil
	}
	stmt := statements[0]
	if stmt.OtherTables || stmt.Reshaped || len(stmt.Uncredited) > 0 {
		return nil
	}
	rel, ok := recordrelations.Lookup(stmt.Relations[0])
	if !ok || rel.Presentation.Noun == "" {
		return nil
	}
	fact := &api.ActionFact{Kind: api.ActionFactFound, Count: stmt.Rows, Noun: rel.Presentation.Noun}
	if rel.Presentation.Total == nil {
		return fact
	}
	if stmt.Totals == nil {
		return nil
	}
	fact.Count = 0
	for level, n := range stmt.Totals {
		fact.Count += int(n)
		switch api.FindingLevel(strings.ToLower(level)) {
		case api.FindingLevelCritical, api.FindingLevelHigh:
			fact.High += int(n)
		case api.FindingLevelMedium:
			fact.Medium += int(n)
		case api.FindingLevelLow:
			fact.Low += int(n)
		case api.FindingLevelInfo, api.FindingLevelUnknown:
			// Counted only in the total.
		}
	}
	return fact
}

// presentDatabaseStep names an operation on one of the host's databases, and
// counts what a single complete read found.
func presentDatabaseStep(ctx context.Context, tx *sql.Tx, program string, receipt api.CommandExecutionReceipt, g *activityGroup) error {
	database := recordrelations.Database(stringArgument(g.input.arguments, toolcontract.DatabaseArgument))
	if receipt.NativeCommand != databaseCommand && g.input.operation != databaseCommand || database == "" {
		return nil
	}
	statements, err := readGroupStatements(ctx, tx, program, receipt, *g)
	if err != nil {
		return err
	}
	rule := databaseRule(database, statements)
	g.input.step = &rule
	// Inside a pipeline the agent got what a later stage made of the rows, and an
	// execution that stopped after a statement completed has not answered.
	whole := receipt.Complete && receipt.StatusCode != nil && *receipt.StatusCode == 0
	if statements.known && len(statements.asked) == 0 && !statements.changed && !g.input.pipeline && g.counts.total == 1 && whole {
		g.input.found = recordsFound(statements.reads)
	}
	return nil
}
