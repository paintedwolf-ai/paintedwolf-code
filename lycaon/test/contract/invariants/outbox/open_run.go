package outbox

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// RunFamily keeps an ended workflow run closed: what gives a run another row
// asks in its own transaction whether the run still takes work.
var RunFamily = invariants.Family{Name: "open-run", Invariants: []invariants.Invariant{
	{
		Name:  "additions-ask-their-run",
		Claim: "What gives a workflow run another row asks in the same transaction whether the run still takes work.",
		Anchors: []invariants.Anchor{
			invariants.Decl("internal/workflow/runstate", "RequireOpenRun"),
			invariants.Decl("internal/workflow/runstate", "RefuseEnded"),
			invariants.Decl("internal/workflow/persistence", "revisionConflictAt"),
		},
		Exempt: runRecords, Check: additionsAskTheirRun,
	},
}}

// runDoors ask whether a run takes work. A write at the revision the run was
// read at asks too: it reports the conflict when the run ended meanwhile.
var runDoors = map[string]bool{
	lycaonModule + "/internal/workflow/runstate.RequireOpenRun":        true,
	lycaonModule + "/internal/workflow/runstate.RefuseEnded":           true,
	lycaonModule + "/internal/workflow/persistence.revisionConflictAt": true,
}

// runRecords give a run a row that starts nothing, each with the reason an
// ended run may still get it.
var runRecords = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "internal/workflow/persistence/verdicts.go:PrepareVerdictOperation", Reason: "keeps the receipt of a submitted verdict; the verdict itself commits at the run's revision"},
	{Call: "check", Finding: "violation", Key: "internal/scan/store_contexts.go:bindScanRecipientsTx", Reason: "records which run asked for a scan or its full pass; the scan belongs to the project and goes on without the run"},
	{Call: "check", Finding: "violation", Key: "internal/scan/store_execution.go:MarkPendingSuperseded", Reason: "moves the record of who asked from a superseded scan to its replacement"},
	{Call: "check", Finding: "violation", Key: "internal/scan/full_pass.go:BindFullPassRequester", Reason: "records which run asked for a full pass; the pass belongs to the project and goes on without the run"},
	{Call: "check", Finding: "violation", Key: "internal/worker/sql_landed_change.go:insertLandedChangeTx", Reason: "records a change that is already in the project, and the scan it needs whether or not the run goes on"},
	{Call: "check", Finding: "violation", Key: "internal/progress/sql_transition.go:Observe", Reason: "names the run beside the plan of the session, which outlives the run"},
	{Call: "check", Finding: "violation", Key: "internal/progress/sql_transition.go:BindRun", Reason: "names the run beside the plan of the session, which outlives the run"},
	{Call: "check", Finding: "violation", Key: "internal/progress/sql_transition.go:SeedIfMissing", Reason: "names the run beside the plan of the session, which outlives the run"},
	{Call: "check", Finding: "violation", Key: "internal/progress/progresstest/store.go:commit", Reason: "writes the plan of the session for a test, as Observe does"},
	{Call: "check", Finding: "violation", Key: "internal/progress/plan_rows.go:MintItem", Reason: "gives out an item number of the plan of the session and names no run"},
	{Call: "check", Finding: "violation", Key: "internal/progress/plan_rows.go:MintCheck", Reason: "gives out a check number of the plan of the session and names no run"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_sessions.go:createSession", Reason: "opens a session with its first messages, which name no run"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_transcript_write.go:commitAppend", Reason: "keeps what was said in a session, which outlives the run; a message only names the run it came from"},
	{Call: "check", Finding: "violation", Key: "internal/visual/records.go:Commit", Reason: "records a file that a tool already made"},
	{Call: "check", Finding: "violation", Key: "internal/visual/records.go:BindEvidenceHandleTx", Reason: "names the evidence of a file that is already recorded"},
}

func additionsAskTheirRun(r *invariants.Run) {
	scan := scanOf(r, lycaonOutbox)
	additions, err := runAdditions(r.Tree(lycaonOutbox.queriesDir, ".sql"), runColumns(r))
	r.Must(err)
	r.Expect(len(additions), "queries that give a run a row")
	asks, covered := scan.scopes(runDoors)
	tables := map[*outboxFunc]map[string]bool{}
	for _, fn := range scan.funcs {
		tables[fn] = map[string]bool{}
		for query := range fn.queries {
			if table := additions[query]; table != "" {
				tables[fn][table] = true
			}
		}
	}
	scan.charge(asks, covered, func(fn *outboxFunc) map[string]bool { return tables[fn] })
	for _, fn := range scan.funcs {
		if fn.queryLayer || asks[fn] || covered[fn] {
			continue
		}
		if added := slices.Sorted(maps.Keys(tables[fn])); len(added) > 0 {
			r.ReportAt(fn.pos, invariants.ID{Call: "check", Finding: "violation", Key: fn.key}, "%s adds %s to a workflow run without asking whether the run still takes work; call runstate.RequireOpenRun in the transaction that writes, or record here why an ended run may still get it", fn.key, strings.Join(added, ", "))
		}
	}
}

// runColumns maps each table with a workflow run on its rows to the columns
// that name the run.
func runColumns(r *invariants.Run) map[string][]string {
	rows, err := invariants.Schema(r.Corpus).Query(`
		SELECT m.name, f."from" FROM sqlite_schema m JOIN pragma_foreign_key_list(m.name) f
		WHERE m.type = 'table' AND f."table" = 'workflow_runs'
		UNION
		SELECT m.name, c.name FROM sqlite_schema m JOIN pragma_table_info(m.name) c
		WHERE m.type = 'table' AND c.name = 'workflow_run_id'`)
	r.Must(err)
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var table, column string
		r.Must(rows.Scan(&table, &column))
		out[table] = append(out[table], column)
	}
	r.Must(rows.Err())
	r.Expect(len(out), "tables with a workflow run")
	return out
}

var (
	insertsInto = regexp.MustCompile(`(?is)\bINSERT\s+(?:OR\s+\w+\s+)?INTO\s+([a-zA-Z_]\w*)`)
	updatesSet  = regexp.MustCompile(`(?is)\bUPDATE\s+([a-zA-Z_]\w*)\s+SET\b(.*?)(?:\bWHERE\b|$)`)
	assigned    = regexp.MustCompile(`([a-zA-Z_]\w*)\s*=`)
)

// runAdditions maps each query that inserts a row with a run, or gives an
// existing row its run, to the table it writes.
func runAdditions(files []invariants.TreeFile, runs map[string][]string) (map[string]string, error) {
	out := map[string]string{}
	err := eachQuery(files, func(name, body string) {
		for _, match := range insertsInto.FindAllStringSubmatch(body, -1) {
			if table := strings.ToLower(match[1]); runs[table] != nil {
				out[name] = table
			}
		}
		for _, match := range updatesSet.FindAllStringSubmatch(body, -1) {
			table := strings.ToLower(match[1])
			for _, set := range assigned.FindAllStringSubmatch(match[2], -1) {
				if slices.Contains(runs[table], strings.ToLower(set[1])) {
					out[name] = table
				}
			}
		}
	})
	if err != nil {
		return nil, fmt.Errorf("read the queries: %w", err)
	}
	return out, nil
}
