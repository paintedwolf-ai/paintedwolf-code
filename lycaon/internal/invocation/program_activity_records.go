package invocation

import (
	"context"
	"database/sql"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

// databaseCommand is the only command that records what its statements read.
const databaseCommand = "sqlite3"

// maxGroupReads bounds the distinct reads compared for one repeated operation.
const maxGroupReads = 32

// readGroupStatements reads what every execution of the group read. It returns
// nil when an execution completed no statement or there are too many to compare.
func readGroupStatements(ctx context.Context, tx *sql.Tx, program string, receipt api.CommandExecutionReceipt, g activityGroup) (out []api.CommandDatabaseStatement, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT statements_json FROM invocation_program_executions WHERE program_id=? AND node_id=? AND operation_id=? AND scope_json=? LIMIT ?`,
		program, receipt.NodeID, g.input.operation, g.input.scope, maxGroupReads+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	known, count := true, 0
	for rows.Next() {
		var encoded string
		if err := rows.Scan(&encoded); err != nil {
			return nil, err
		}
		reads, err := toolcontract.DecodeDatabaseReads(encoded)
		if err != nil {
			return nil, err
		}
		count++
		if reads == nil || len(reads.Statements) == 0 || reads.Omitted > 0 || count > maxGroupReads {
			known = false
			continue
		}
		out = append(out, reads.Statements...)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !known {
		return nil, nil
	}
	return out, nil
}

// recordReader is the tool whose card presents the statements: the one that
// every relation they read names. It is empty when they read anything else,
// reshaped the rows or earned no credit for rows that could have it.
func recordReader(statements []api.CommandDatabaseStatement) string {
	reader := ""
	for _, stmt := range statements {
		if len(stmt.Relations) == 0 || stmt.OtherTables || stmt.Reshaped || len(stmt.Uncredited) > 0 {
			return ""
		}
		for _, name := range stmt.Relations {
			rel, ok := recordrelations.Lookup(name)
			if !ok || rel.Presentation.Tool == "" || (reader != "" && reader != rel.Presentation.Tool) {
				return ""
			}
			reader = rel.Presentation.Tool
		}
	}
	return reader
}

// recordRule is the row of a read that has a reader's card.
func recordRule(reader string) activityRule {
	return activityRule{
		role: nativemanifest.ActivityRolePrimary, group: sentenceCase(toolpresentation.Headline(reader)), label: toolpresentation.Label(reader),
		phase: api.CommandActivityPhaseInspect, headlineTier: 1, reader: reader,
	}
}

func sentenceCase(text string) string {
	first, size := utf8.DecodeRuneInString(text)
	if size == 0 {
		return ""
	}
	return string(unicode.ToUpper(first)) + text[size:]
}

// recordsFound is the number one statement states, or nil. A partial read
// states none, because its count is not how many there are.
func recordsFound(statements []api.CommandDatabaseStatement) *api.ActionFact {
	if len(statements) != 1 || len(statements[0].Relations) != 1 || toolcontract.PartialRead(statements[0]) {
		return nil
	}
	stmt := statements[0]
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

// presentRecordRead chooses the card of an operation that only read records.
// Inside a pipeline the agent got what a later stage made of the rows.
func presentRecordRead(ctx context.Context, tx *sql.Tx, program string, receipt api.CommandExecutionReceipt, g *activityGroup) error {
	if receipt.NativeCommand != databaseCommand || g.input.pipeline || g.counts.effects > 0 || g.counts.uncertain > 0 {
		return nil
	}
	statements, err := readGroupStatements(ctx, tx, program, receipt, *g)
	if err != nil {
		return err
	}
	g.input.reader = recordReader(statements)
	// An execution that stopped after a statement completed has not answered.
	whole := receipt.Complete && receipt.StatusCode != nil && *receipt.StatusCode == 0
	if g.input.reader != "" && g.counts.total == 1 && whole {
		g.input.found = recordsFound(statements)
	}
	return nil
}
