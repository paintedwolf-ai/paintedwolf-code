package records_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every scan relation answers for every state of a scan: with its rows, with
// what it lacks, or with a refusal.
func TestScanRecordsSayWhatTheyLack(t *testing.T) {
	finding := func(rule, path string) api.SecurityFinding {
		return findingstest.Finding(rule, api.FindingLevelHigh, rule, path, 1)
	}
	scan := func(id string, change func(*api.CodeScan), found ...api.SecurityFinding) api.CodeScan {
		s := answerScan("scan-"+id, "pass-"+id, "opengrep", found...)
		s.TargetPaths = []string{"a.go"}
		s.Warnings = []api.ScanWarning{{Kind: api.ScanWarningRuleParseError, File: "a.go"}}
		change(&s)
		return s
	}
	unfinished := func(status api.CodeScanStatus) func(*api.CodeScan) {
		return func(s *api.CodeScan) { s.Status, s.CoverageStatus, s.Warnings = status, "", nil }
	}
	done := scan("done", func(*api.CodeScan) {}, finding("r.open", "a.go"))
	pruned := scan("pruned", func(s *api.CodeScan) {
		s.DetailPrunedAt, s.Warnings = "2026-12-22T01:00:00Z", nil
		s.FindingsCount, s.FindingsByLevel = 1, map[string]int{"high": 1}
	})
	hidden := scan("hidden", func(s *api.CodeScan) {
		s.TargetPaths = append(s.TargetPaths, "private/key.go")
		s.Warnings = append(s.Warnings, api.ScanWarning{Kind: api.ScanWarningRuleParseError, File: "private/key.go"})
	}, finding("r.open", "a.go"), finding("r.secret", "private/key.go"))
	running, failed := scan("running", unfinished(api.CodeScanStatusRunning)), scan("failed", unfinished(api.CodeScanStatusFailed))

	wanted := []string{"opengrep"}
	provider := answerProvider([]api.CodeScan{hidden},
		answerPass{"pass-done", "settled", wanted, []api.CodeScan{done}}, answerPass{"pass-failed", "settled", wanted, []api.CodeScan{failed}},
		answerPass{"pass-pruned", "settled", wanted, []api.CodeScan{pruned}}, answerPass{"pass-hidden", "settled", wanted, []api.CodeScan{hidden}},
		answerPass{"pass-running", "running", wanted, []api.CodeScan{running}},
	)
	coordinator := provider.Coordinator.(*stubCoordinator)
	coordinator.compareResp["scan-done->scan-hidden"] = &scanbase.Comparison{NewFindings: hidden.Findings}
	coordinator.compareResp["scan-hidden->scan-done"] = &scanbase.Comparison{ResolvedFindings: done.Findings, Truncated: true}
	coordinator.compareErr = map[string]error{
		"scan-done->scan-running": &scanbase.CompareReject{Code: policycode.ScanCompareNotComplete},
		"scan-done->scan-failed":  &scanbase.CompareReject{Code: policycode.ScanCompareNotComplete},
	}
	public := func(rel string) bool { return !strings.HasPrefix(rel, "private/") }
	readers := answerReaders(provider, func(context.Context) (func(string) bool, error) { return public, nil })
	run, err := runAccounting{scans: []api.CodeScan{hidden}}.RunInventory(t.Context(), "", scanfindings.InventoryScope{RootPath: answerRoot, Readable: public})
	testutil.FailErr(t, "revision", err)

	const (
		settling = recordrelations.ReasonSettling
		gone     = recordrelations.ReasonNotRetained
		withheld = recordrelations.ReasonWithheld
	)
	incomplete, missing, uncompared := policycode.ScanNotComplete, policycode.ScanNotFound, policycode.ScanCompareNotComplete
	var cases []recordtest.Answer
	for _, relation := range []string{"scan_findings", "scan_groups", "scan_coverage"} {
		of := func(state string) string {
			return fmt.Sprintf("SELECT scan_id FROM %s WHERE scan_id = 'scan-%s'", relation, state)
		}
		cases = append(cases,
			recordtest.Answer{State: "complete", SQL: of("done"), Rows: 1, First: "scan-done"},
			recordtest.Answer{State: "running", SQL: of("running"), Refused: incomplete},
			recordtest.Answer{State: "failed", SQL: of("failed"), Refused: incomplete},
			recordtest.Answer{State: "unknown", SQL: of("unknown"), Refused: missing},
			recordtest.Answer{State: "detail not kept", SQL: of("pruned"), Lacks: gone},
			recordtest.Answer{State: "hidden", SQL: of("hidden"), Rows: 1, Lacks: withheld},
			recordtest.Answer{State: "every scan", SQL: "SELECT scan_id FROM " + relation, Rows: 2, Lacks: settling},
			// A scan reached through a join was not named: its state is in the scans.
			recordtest.Answer{State: "failed, joined", SQL: "SELECT x.scan_id FROM scan_runs r JOIN " + relation + " x ON x.scan_id = r.scan_id WHERE r.state = 'failed'"},
		)
	}
	of := func(form, state string) string { return fmt.Sprintf(form, state) }
	const (
		totals  = "SELECT finding_count FROM scan_totals('scan-%s') WHERE finding_count > 0"
		forPass = "SELECT finding_count FROM scan_totals_for_pass('pass-%s') WHERE finding_count > 0"
		runs    = "SELECT state, target_paths FROM scan_runs WHERE scan_id = 'scan-%s'"
		status  = "SELECT COALESCE(SUM(open_count), 'unknown') FROM scan_status WHERE pass_id = 'pass-%s'"
	)
	cases = append(cases,
		recordtest.Answer{State: "complete", SQL: of(totals, "done"), Rows: 1, First: "1"},
		recordtest.Answer{State: "running", SQL: of(totals, "running"), Lacks: settling},
		recordtest.Answer{State: "failed", SQL: "SELECT DISTINCT state, scope_complete FROM scan_totals('scan-failed')", Rows: 1, First: "failed|0"},
		recordtest.Answer{State: "unknown", SQL: of(totals, "unknown"), Refused: missing},
		recordtest.Answer{State: "detail not kept", SQL: of(totals, "pruned"), Rows: 1, First: "1", Lacks: gone},
		recordtest.Answer{State: "hidden", SQL: of(totals, "hidden"), Rows: 1, First: "1", Lacks: withheld},
		recordtest.Answer{State: "complete", SQL: of(forPass, "done"), Rows: 1, First: "1"},
		recordtest.Answer{State: "running", SQL: of(forPass, "running"), Lacks: settling},
		recordtest.Answer{State: "unknown", SQL: of(forPass, "unknown"), Refused: policycode.ScanPassNotFound},
		recordtest.Answer{State: "detail not kept", SQL: of(forPass, "pruned"), Rows: 1, First: "1", Lacks: gone},
		recordtest.Answer{State: "hidden", SQL: of(forPass, "hidden"), Rows: 1, First: "1", Lacks: withheld},
		recordtest.Answer{State: "complete", SQL: of(runs, "done"), Rows: 1, First: `complete|["a.go"]`},
		recordtest.Answer{State: "running", SQL: of(runs, "running"), Rows: 1, First: `running|["a.go"]`},
		recordtest.Answer{State: "failed", SQL: of(runs, "failed"), Rows: 1, First: `failed|["a.go"]`},
		recordtest.Answer{State: "unknown", SQL: of(runs, "unknown")},
		recordtest.Answer{State: "hidden", SQL: of(runs, "hidden"), Rows: 1, First: `complete|["a.go"]`, Lacks: withheld},
		recordtest.Answer{State: "hidden, not asked for", SQL: "SELECT state FROM scan_runs WHERE scan_id = 'scan-hidden'", Rows: 1, First: "complete"},
		recordtest.Answer{State: "hidden", SQL: "SELECT rule_id FROM scan_comparison('scan-hidden', 'scan-done')", Rows: 1, First: "r.open", Lacks: withheld},
		recordtest.Answer{State: "list cut short", SQL: "SELECT rule_id FROM scan_comparison('scan-done', 'scan-hidden')", Rows: 1, Lacks: recordrelations.ReasonBudget},
		recordtest.Answer{State: "running", SQL: "SELECT rule_id FROM scan_comparison('scan-running', 'scan-done')", Refused: uncompared},
		recordtest.Answer{State: "failed", SQL: "SELECT rule_id FROM scan_comparison('scan-failed', 'scan-done')", Refused: uncompared},
		recordtest.Answer{State: "hidden", SQL: "SELECT status FROM scan_accounting('opengrep', '" + run.Revision + "')", Rows: 1, First: "unaccounted", Lacks: withheld},
	)
	recordtest.CheckAnswers(t, readers, false, cases)
	recordtest.CheckAnswers(t, readers, true, []recordtest.Answer{
		{State: "complete", SQL: of(status, "done"), Rows: 1, First: "1"},
		{State: "running", SQL: of(status, "running"), Rows: 1, First: "unknown", Lacks: settling},
		{State: "detail not kept", SQL: of(status, "pruned"), Rows: 1, First: "unknown", Lacks: gone},
	})

	provider.ScopedScanLimit = 1
	recordtest.CheckAnswers(t, readers, false, []recordtest.Answer{
		{State: "list cut short", SQL: "SELECT state FROM scan_runs", Rows: 1, Lacks: recordrelations.ReasonBudget},
		{State: "list cut short", SQL: "SELECT rule_id FROM scan_findings", Rows: 1, Lacks: recordrelations.ReasonBudget},
	})
}
