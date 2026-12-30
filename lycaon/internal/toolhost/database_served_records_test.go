package toolhost

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func oneRow[R any](row R) func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
	return func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
		return []R{row}, nil, nil
	}
}

func evidenceReaders(session, rootID string) *recordrelations.Readers {
	body, high, open, opengrep := "words", "high", "open", "opengrep"
	exit := int64(1)
	return &recordrelations.Readers{
		MessageParts:      oneRow(recordrelations.MessagePartsRow{MessageId: "m1", PartOrd: 1, Kind: "text", Body: &body}),
		Messages:          oneRow(recordrelations.MessagesRow{MessageId: "m1", Ord: 1, Role: "user", CreatedAt: "2026-12-20T00:00:00Z", Body: body}),
		Observations:      oneRow(recordrelations.ObservationsRow{HandleId: "h1", SessionId: session, Tool: "command", Kind: "command", Status: "completed", CreatedAt: "2026-12-20T00:00:00Z"}),
		ObservationLines:  oneRow(recordrelations.ObservationLinesRow{HandleId: "h1", SessionId: session, LineNo: 1, Text: "line"}),
		Output:            oneRow(recordrelations.OutputRow{Seq: 1, Epoch: "run-1", TaskId: "t1", EndOffset: 4, Text: "line"}),
		ProcessDetails:    oneRow(recordrelations.ProcessDetailsRow{Id: "t1", Incarnation: "run-1", Mode: "background", Command: "make", ExitCode: &exit, StartedAt: "2026-12-20T00:00:00Z"}),
		Secrets:           oneRow(recordrelations.SecretsRow{Reference: "s1", Name: "token", Scope: "chat", Origin: "user", State: "active", CreatedAt: "2026-12-20T00:00:00Z"}),
		ScanComparison:    oneRow(recordrelations.ScanComparisonRow{RootId: rootID, ChangeKind: "new", Fingerprint: "f1", Severity: high, RuleId: "R1", BaselineScanId: "scan-0"}),
		ScanFindings:      oneRow(recordrelations.ScanFindingsRow{ScanId: "scan-1", Fingerprint: "f1", Scanner: opengrep, Kind: "static", RuleId: "R1", Severity: high, State: open, RootId: &rootID, Summary: "summary"}),
		ScanTotals:        oneRow(recordrelations.ScanTotalsRow{RootId: rootID, Severity: &high, State: &open, Scanner: &opengrep, FindingCount: 1}),
		ScanTotalsForPass: oneRow(recordrelations.ScanTotalsForPassRow{RootId: rootID, ScanId: "scan-1", Severity: &high, State: &open, Scanner: &opengrep, FindingCount: 1}),
		SourceChanges:     oneRow(recordrelations.SourceChangesRow{Epoch: "e-" + rootID, Seq: 1, RootId: &rootID, Path: "a.go", Actor: "coordinator", EffectKind: "edit", ChangeClass: "edit", Timestamp: "2026-12-20T00:00:00Z"}),
		SourceDiff:        oneRow(recordrelations.SourceDiffRow{Hunk: 1, Op: "+", Text: "line"}),
		SourceLines:       oneRow(recordrelations.SourceLinesRow{RootId: rootID, Path: "a.go", StartLine: 1, EndLine: 2, Actor: "coordinator"}),
	}
}

// Whatever database serves an evidence relation, and whether its rows earn
// credit or not, the query offered for it opens that database and earns the
// credit. A relation with arguments has no query that stands alone.
func TestOfferedRecordQueriesOpenTheDatabaseThatServed(t *testing.T) {
	arguments := map[recordrelations.Name]string{
		recordrelations.ScanComparison:    `('scan-1', 'scan-0')`,
		recordrelations.ScanTotals:        `('scan-1')`,
		recordrelations.ScanTotalsForPass: `('pass-1')`,
		recordrelations.SourceDiff:        `('a.go', 'v1', 'v2')`,
		recordrelations.ObservationLines:  ` WHERE handle_id = 'h1'`,
	}
	f, _, _, _ := recordsFixture(t, []string{"one", "two"})
	serveRecords(t, f, evidenceReaders(f.Session, ""), func(rootID string) *recordrelations.Readers { return evidenceReaders(f.Session, rootID) })

	resolve := func(t *testing.T, handle string) (query, root string) {
		t.Helper()
		got, ok := evidence.ResolveUncreditedCitation(f.Session, 0, []string{handle}, func(_, rootID string) bool { root = rootID; return true })
		if !ok {
			t.Fatalf("no uncredited read under %s", handle)
		}
		if got.Database == "" {
			return "", root
		}
		if got.Query != "" {
			return "sqlite3 -readonly " + got.Database + ` "` + got.Query + `"`, root
		}
		rel, _ := recordrelations.Lookup(got.Relation)
		return shell.DirectRecordQuery(rel, rel.Database, got.Database), root
	}
	for _, rel := range recordrelations.All() {
		if rel.Evidence.Kind == "" || rel.Evidence.Kind == "none" {
			continue
		}
		served, wantRoot := `"$db/`+workspace.RecordsName+`"`, ""
		if rel.Database == recordrelations.RootDatabase {
			served, wantRoot = `"$db/two.db"`, "r2"
		}
		columns := slices.Clone(rel.Evidence.Identity)
		for _, column := range rel.Evidence.Content {
			if !slices.Contains(columns, column) {
				columns = append(columns, column)
			}
		}
		attached := strings.Trim(served, `"`)
		for route, open := range map[string]struct{ command, table string }{
			"opened directly":        {`sqlite3 -readonly ` + served + ` "`, string(rel.Name)},
			"attached to a root":     {`sqlite3 -readonly "$db/one.db" "ATTACH '` + attached + `' AS served; `, "served." + string(rel.Name)},
			"attached to records.db": {`sqlite3 -readonly "$db/records.db" "ATTACH '` + attached + `' AS served; `, "served." + string(rel.Name)},
		} {
			if rel.Database == recordrelations.RecordsDatabase && route == "attached to records.db" {
				continue
			}
			t.Run(string(rel.Name)+" "+route, func(t *testing.T) {
				from := " FROM " + open.table + arguments[rel.Name]
				rows := open.command + "SELECT " + strings.Join(columns, ", ") + from + `"`
				_, delivered := runRecordsCommand(t, f, rows)
				if len(delivered) != 1 || delivered[0].Kind != string(rel.Evidence.Kind) || delivered[0].SourceDelivery == nil {
					t.Fatalf("%s delivered %+v, want one %s record", rows, delivered, rel.Evidence.Kind)
				}
				pin := delivered[0].SourceDelivery.Source.SourceID

				check := func(what, query, root string) {
					t.Helper()
					if len(rel.Arguments) > 0 {
						if query != "" {
							t.Errorf("%s offers %q for a relation with arguments", what, query)
						}
						return
					}
					if root != wantRoot {
						t.Errorf("%s belongs to root %q, want %q", what, root, wantRoot)
					}
					if !strings.HasPrefix(query, "sqlite3 -readonly "+served+" ") {
						t.Fatalf("%s offers %q, want one that opens %s", what, query, served)
					}
					if _, again := runRecordsCommand(t, f, query); len(again) != 1 || again[0].SourceDelivery == nil || again[0].SourceDelivery.Source.SourceID != pin {
						t.Errorf("%s offers %q, which delivers %+v, want %s", what, query, again, pin)
					}
				}
				evidence.ClearUncreditedRecords(f.Session)
				runRecordsCommand(t, f, rows+" > kept.txt")
				query, root := resolve(t, pin)
				check("a record that was cut", query, root)

				evidence.ClearUncreditedRecords(f.Session)
				out, _ := runRecordsCommand(t, f, open.command+"SELECT count(*)"+from+`"`)
				evidence.BindUncreditedCommandHandle(f.Session, out.ProgramID, "command#1")
				query, root = resolve(t, "command#1")
				check("an aggregated read", query, root)
			})
		}
	}
}

// Each reason a record answer can be incomplete has an explanation of its own.
func TestEveryIncompleteReasonIsExplained(t *testing.T) {
	recordsFixture(t, nil)
	explained := map[string]recordrelations.IncompleteReason{}
	for _, reason := range recordrelations.IncompleteReasons() {
		meaning, err := incompleteMeaning(t.Context(), shell.Result{IncompleteEvidence: true, Coverage: []recordrelations.CoverageEntry{{Relation: recordrelations.ScanFindings, Reason: reason}}})
		testutil.FailErr(t, "incomplete meaning", err)
		_, explanation, _ := strings.Cut(meaning, "("+string(reason)+"):")
		if explanation = strings.Trim(explanation, " ."); explanation == "" || explained[explanation] != "" {
			t.Errorf("%s: explanation %q, also that of %q", reason, explanation, explained[explanation])
		}
		explained[explanation] = reason
	}
}
