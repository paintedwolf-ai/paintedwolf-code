package records_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/scan/requests"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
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
		s.FindingsCount, s.FindingsStored, s.FindingsByLevel = 1, new(1), map[string]int{"high": 1}
	})
	hidden := scan("hidden", func(s *api.CodeScan) {
		s.TargetPaths = append(s.TargetPaths, "private/key.go")
		s.Warnings = append(s.Warnings, api.ScanWarning{Kind: api.ScanWarningRuleParseError, File: "private/key.go"})
	}, finding("r.open", "a.go"), finding("r.secret", "private/key.go"))
	running, failed := scan("running", unfinished(api.CodeScanStatusRunning)), scan("failed", unfinished(api.CodeScanStatusFailed))

	wanted := []string{"opengrep"}
	ended := map[string]api.CodeScanStatus{
		"timed-out": api.CodeScanStatusTimedOut, "canceled": api.CodeScanStatusCanceled, "superseded": api.CodeScanStatusSuperseded,
	}
	passes := []answerPass{
		{"pass-done", "settled", wanted, []api.CodeScan{done}}, {"pass-failed", "settled", wanted, []api.CodeScan{failed}},
		{"pass-pruned", "settled", wanted, []api.CodeScan{pruned}}, {"pass-hidden", "settled", wanted, []api.CodeScan{hidden}},
		{"pass-running", "running", wanted, []api.CodeScan{running}},
	}
	for id, status := range ended {
		passes = append(passes, answerPass{"pass-" + id, "settled", wanted, []api.CodeScan{scan(id, unfinished(status))}})
	}
	provider := answerProvider([]api.CodeScan{hidden}, passes...)
	coordinator := provider.Coordinator.(*stubCoordinator)
	coordinator.compareResp["scan-done->scan-hidden"] = &scanbase.Comparison{NewFindings: hidden.Findings}
	coordinator.compareResp["scan-hidden->scan-done"] = &scanbase.Comparison{ResolvedFindings: done.Findings, Truncated: true}
	coordinator.compareErr = map[string]error{
		"scan-done->scan-running": &scanbase.CompareReject{Code: policycode.ScanCompareNotComplete},
		"scan-done->scan-failed":  &scanbase.CompareReject{Code: policycode.ScanCompareNotComplete},
	}
	public := func(rel string) bool { return !strings.HasPrefix(rel, "private/") }
	readers := answerReaders(provider, func(context.Context) (scanfindings.PathScope, error) {
		return scanfindings.PathScope{Readable: public, Restricted: true}, nil
	})
	run, err := runAccounting{scans: []api.CodeScan{hidden}}.RunInventory(t.Context(), "", scanfindings.InventoryScope{RootPath: answerRoot, Readable: public, Restricted: true})
	testutil.FailErr(t, "revision", err)

	const (
		settling = recordrelations.ReasonSettling
		noResult = recordrelations.ReasonNotCompleted
		gone     = recordrelations.ReasonNotRetained
		withheld = recordrelations.ReasonWithheld
	)
	incomplete, missing, uncompared := policycode.ScanNotComplete, policycode.ScanNotFound, policycode.ScanCompareNotComplete
	joined := func(relation, state string) string {
		return "SELECT x.scan_id FROM scan_runs r JOIN " + relation + " x ON x.scan_id = r.scan_id WHERE r.state = '" + state + "'"
	}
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
			recordtest.Answer{State: "running, joined", SQL: joined(relation, "running"), Lacks: settling},
			recordtest.Answer{State: "failed, joined", SQL: joined(relation, "failed"), Lacks: noResult},
			recordtest.Answer{State: "failed, from a subquery",
				SQL: "SELECT scan_id FROM " + relation + " WHERE scan_id = (SELECT scan_id FROM scan_runs WHERE state = 'failed')", Lacks: noResult},
		)
		for id, status := range ended {
			cases = append(cases,
				recordtest.Answer{State: id, SQL: of(id), Refused: incomplete},
				recordtest.Answer{State: id + ", joined", SQL: joined(relation, string(status)), Lacks: noResult})
		}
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
		recordtest.Answer{State: "failed", SQL: "SELECT DISTINCT state, scope_complete FROM scan_totals('scan-failed')", Rows: 1, First: "failed|0", Lacks: noResult},
		recordtest.Answer{State: "unknown", SQL: of(totals, "unknown"), Refused: missing},
		recordtest.Answer{State: "detail not kept", SQL: of(totals, "pruned"), Lacks: gone},
		recordtest.Answer{State: "hidden", SQL: of(totals, "hidden"), Rows: 1, First: "1", Lacks: withheld},
		recordtest.Answer{State: "complete", SQL: of(forPass, "done"), Rows: 1, First: "1"},
		recordtest.Answer{State: "running", SQL: of(forPass, "running"), Lacks: settling},
		recordtest.Answer{State: "failed", SQL: of(forPass, "failed"), Lacks: noResult},
		recordtest.Answer{State: "unknown", SQL: of(forPass, "unknown"), Refused: policycode.ScanPassNotFound},
		recordtest.Answer{State: "detail not kept", SQL: of(forPass, "pruned"), Lacks: gone},
		recordtest.Answer{State: "hidden", SQL: of(forPass, "hidden"), Rows: 1, First: "1", Lacks: withheld},
		recordtest.Answer{State: "complete", SQL: of(runs, "done"), Rows: 1, First: `complete|["a.go"]`},
		recordtest.Answer{State: "running", SQL: of(runs, "running"), Rows: 1, First: `running|["a.go"]`},
		recordtest.Answer{State: "failed", SQL: of(runs, "failed"), Rows: 1, First: `failed|["a.go"]`},
		recordtest.Answer{State: "unknown", SQL: of(runs, "unknown")},
		recordtest.Answer{State: "hidden", SQL: of(runs, "hidden"), Rows: 1, First: `complete|["a.go"]`, Lacks: withheld},
		recordtest.Answer{State: "hidden, not asked for", SQL: "SELECT state FROM scan_runs WHERE scan_id = 'scan-hidden'", Rows: 1, First: "complete"},
		recordtest.Answer{State: "hidden", SQL: "SELECT rule_id FROM scan_comparison('scan-hidden', 'scan-done')", Rows: 1, First: "r.open", Lacks: withheld},
		recordtest.Answer{State: "running", SQL: "SELECT rule_id FROM scan_comparison('scan-running', 'scan-done')", Refused: uncompared},
		recordtest.Answer{State: "failed", SQL: "SELECT rule_id FROM scan_comparison('scan-failed', 'scan-done')", Refused: uncompared},
		recordtest.Answer{State: "hidden", SQL: "SELECT status FROM scan_accounting('opengrep', '" + run.Revision + "')", Rows: 1, First: "unaccounted", Lacks: withheld},
	)
	recordtest.CheckAnswers(t, readers, false, cases)
	recordtest.CheckAnswers(t, readers, true, []recordtest.Answer{
		{State: "complete", SQL: of(status, "done"), Rows: 1, First: "1"},
		{State: "failed", SQL: "SELECT DISTINCT state, complete, open_count IS NULL FROM scan_status WHERE pass_id = 'pass-failed'", Rows: 1, First: "settled|0|1", Lacks: noResult},
		{State: "failed, count not asked for", SQL: "SELECT DISTINCT state FROM scan_status WHERE pass_id = 'pass-failed'", Rows: 1, First: "settled"},
		{State: "hidden", SQL: of(status, "hidden"), Rows: 1, First: "1", Lacks: withheld},
		{State: "running", SQL: of(status, "running"), Rows: 1, First: "unknown", Lacks: settling},
		{State: "detail not kept", SQL: of(status, "pruned"), Rows: 1, First: "unknown", Lacks: gone},
	})

	provider.ScopedScanLimit = 1
	recordtest.CheckAnswers(t, readers, false, []recordtest.Answer{
		{State: "list cut short", SQL: "SELECT state FROM scan_runs", Rows: 1, Lacks: recordrelations.ReasonBudget},
		{State: "list cut short", SQL: "SELECT rule_id FROM scan_findings", Rows: 1, Lacks: recordrelations.ReasonBudget},
	})
	unrestrictedReaders := answerReaders(provider, allPaths)
	recordtest.CheckAnswers(t, unrestrictedReaders, false, []recordtest.Answer{
		{State: "list cut short", SQL: "SELECT rule_id FROM scan_comparison('scan-done', 'scan-hidden')", Rows: 1, Lacks: recordrelations.ReasonBudget},
	})
}

// Without a named scan, a folder's findings lack a result where a scanner's work
// ended without one. Only a later scan that covers the same makes that good.
func TestScanFindingsOfAFolderSayWhichScannersHaveNoResult(t *testing.T) {
	at := func(scanner string, status api.CodeScanStatus, hour int, paths ...string) api.CodeScan {
		s := answerScan(fmt.Sprintf("%s-%d", scanner, hour), "pass-1", scanner)
		s.Status, s.CreatedAt = status, s.CreatedAt.Add(time.Duration(hour)*time.Hour)
		if len(paths) > 0 {
			s.TargetKind, s.TargetPaths = api.ScanTargetPaths, paths
		}
		return s
	}
	const complete, failed, canceled, running = api.CodeScanStatusComplete, api.CodeScanStatusFailed, api.CodeScanStatusCanceled, api.CodeScanStatusRunning
	const noResult = recordrelations.ReasonNotCompleted
	one, both := []string{"opengrep"}, []string{"gitleaks", "opengrep"}
	for state, tc := range map[string]struct {
		wanted []string
		scans  []api.CodeScan
		lacks  recordrelations.IncompleteReason
	}{
		"complete":                             {one, []api.CodeScan{at("opengrep", complete, 1)}, ""},
		"only a failure":                       {one, []api.CodeScan{at("opengrep", failed, 1)}, noResult},
		"failure, then complete":               {one, []api.CodeScan{at("opengrep", complete, 2), at("opengrep", failed, 1)}, ""},
		"complete, then canceled":              {one, []api.CodeScan{at("opengrep", canceled, 2), at("opengrep", complete, 1)}, noResult},
		"failure, then running":                {one, []api.CodeScan{at("opengrep", running, 2), at("opengrep", failed, 1)}, recordrelations.ReasonSettling},
		"another scanner's result":             {both, []api.CodeScan{at("gitleaks", complete, 2), at("opengrep", failed, 1)}, noResult},
		"a scanner that never began":           {both, []api.CodeScan{at("opengrep", complete, 1)}, noResult},
		"full scan failed, then one file":      {nil, []api.CodeScan{at("opengrep", complete, 2, "a.go"), at("opengrep", failed, 1)}, noResult},
		"one file failed, then another file":   {nil, []api.CodeScan{at("opengrep", complete, 2, "b.go"), at("opengrep", failed, 1, "a.go"), at("opengrep", complete, 0)}, noResult},
		"one file failed, then that file":      {nil, []api.CodeScan{at("opengrep", complete, 2, "a.go"), at("opengrep", failed, 1, "a.go"), at("opengrep", complete, 0)}, ""},
		"only one file was ever looked at":     {nil, []api.CodeScan{at("opengrep", complete, 1, "a.go")}, recordrelations.ReasonNotStarted},
		"a scanner no pass owes has a failure": {one, []api.CodeScan{at("opengrep", complete, 1), at("gitleaks", failed, 1)}, noResult},
	} {
		readers := answerReaders(answerProvider(nil, answerPass{"pass-1", "settled", tc.wanted, tc.scans}), allPaths)
		var cases []recordtest.Answer
		for _, relation := range []string{"scan_findings", "scan_groups", "scan_coverage"} {
			cases = append(cases, recordtest.Answer{State: state, SQL: "SELECT scan_id FROM " + relation, Lacks: tc.lacks})
		}
		recordtest.CheckAnswers(t, readers, false, cases)
	}
}

// A scan listed under one pass answers every pass it is bound to.
func TestAScanAnswersEveryPassItIsBoundTo(t *testing.T) {
	shared, own := answerScan("scan-shared", "pass-2", "opengrep"), answerScan("scan-own", "pass-1", "gitleaks")
	shared.CreatedAt = shared.CreatedAt.Add(-time.Hour)
	readers := answerReaders(answerProvider(nil,
		answerPass{"pass-2", "settled", []string{"opengrep"}, []api.CodeScan{shared}},
		answerPass{"pass-1", "settled", []string{"gitleaks", "opengrep"}, []api.CodeScan{own, shared}},
	), allPaths)
	recordtest.CheckAnswers(t, readers, false, []recordtest.Answer{{State: "complete", SQL: "SELECT scan_id FROM scan_findings"}})
}

// Every scanner a pass owes has a result that covers the folder, or every
// relation that speaks of findings says that something is missing.
func TestNoScanRelationHidesAMissingResult(t *testing.T) {
	const complete, failed, running = api.CodeScanStatusComplete, api.CodeScanStatusFailed, api.CodeScanStatusRunning
	type step struct {
		status api.CodeScanStatus
		paths  bool
	}
	// Each history is what one scanner did, oldest first. A scan of single
	// paths runs outside the pass.
	histories := map[string]struct {
		steps   []step
		covered bool
	}{
		"nothing":        {nil, false},
		"ok":             {[]step{{complete, false}}, true},
		"failed":         {[]step{{failed, false}}, false},
		"running":        {[]step{{running, false}}, false},
		"ok, failed":     {[]step{{complete, false}, {failed, false}}, false},
		"failed, ok":     {[]step{{failed, false}, {complete, false}}, true},
		"failed, paths":  {[]step{{failed, false}, {complete, true}}, false},
		"ok, paths":      {[]step{{complete, false}, {complete, true}}, true},
		"only paths":     {[]step{{complete, true}}, false},
		"failed, active": {[]step{{failed, false}, {running, false}}, false},
	}
	scansOf := func(scanner string, steps []step) (inPass, outside []api.CodeScan) {
		for i, step := range steps {
			s := answerScan(fmt.Sprintf("%s-%d", scanner, i), "pass-1", scanner)
			s.Status, s.CreatedAt = step.status, s.CreatedAt.Add(time.Duration(i+1)*time.Minute)
			if step.paths {
				s.TargetKind, s.TargetPaths = api.ScanTargetPaths, []string{"a.go"}
				outside = append(outside, s)
				continue
			}
			inPass = slices.Insert(inPass, 0, s)
		}
		return inPass, outside
	}
	for first, a := range histories {
		for second, b := range histories {
			passA, outsideA := scansOf("opengrep", a.steps)
			passB, outsideB := scansOf("gitleaks", b.steps)
			inPass, outside := slices.Concat(passA, passB), slices.Concat(outsideA, outsideB)
			active := slices.ContainsFunc(inPass, func(s api.CodeScan) bool { return s.Status == running })
			state := "settled"
			if active {
				state = "running"
			}
			provider := answerProvider(inPass,
				answerPass{"pass-1", state, []string{"opengrep", "gitleaks"}, inPass}, answerPass{"pass-outside", "settled", nil, outside})
			readers := answerReaders(provider, allPaths)
			run, err := runAccounting{scans: inPass}.RunInventory(t.Context(), "", scanfindings.InventoryScope{RootPath: answerRoot})
			testutil.FailErr(t, "revision", err)
			asked := []string{
				"SELECT count(*) FROM scan_findings", "SELECT count(*) FROM scan_groups", "SELECT count(*) FROM scan_coverage",
				"SELECT SUM(finding_count) FROM scan_totals_for_pass('pass-1')", "SELECT SUM(open_count) FROM scan_status WHERE pass_id = 'pass-1'",
			}
			if !active {
				asked = append(asked, "SELECT count(*) FROM scan_accounting('', '"+run.Revision+"')")
			}
			for _, sql := range asked {
				_, res, err := recordtest.Query(t.Context(), readers, strings.Contains(sql, "scan_status"), sql)
				testutil.FailErr(t, sql, err)
				if covered := a.covered && b.covered; res.IncompleteEvidence == covered {
					t.Errorf("opengrep %q, gitleaks %q: %s lacks %v, covered %v", first, second, sql, res.Coverage, covered)
				}
			}
		}
	}
}

// Once a pass has a result from every scanner selected today, nothing that came
// before leaves a gap, except that a run's accounting lacks what the pass of
// its own scans failed to find.
func TestACompletePassEndsEveryEarlierGap(t *testing.T) {
	const complete, failed = api.CodeScanStatusComplete, api.CodeScanStatusFailed
	first := answerScan("scan-0", "pass-0", "opengrep").CreatedAt
	at := func(id, passID, scanner string, status api.CodeScanStatus, hour int, paths ...string) api.CodeScan {
		s := answerScan(id, passID, scanner)
		s.Status, s.CreatedAt = status, first.Add(time.Duration(hour)*time.Hour)
		if len(paths) > 0 {
			s.TargetKind, s.TargetPaths = api.ScanTargetPaths, paths
		}
		return s
	}
	kept := at("kept", "pass-0", "opengrep", complete, 1)
	const ownScans = "its own earlier scans"
	oneFile := at("one-file", "pass-files", "opengrep", complete, 5, "a.go")
	for before, scans := range map[string][]api.CodeScan{
		"a pass that never began":                   nil,
		"a failure":                                 {at("bad", "pass-1", "opengrep", failed, 3)},
		"a failure of one file":                     {at("bad", "pass-1", "opengrep", failed, 3, "a.go")},
		"a failure of a scanner no longer selected": {at("bad", "pass-1", "gitleaks", failed, 3)},
	} {
		for how, last := range map[string]api.CodeScan{"scanned again": at("new", "pass-2", "opengrep", complete, 7), "took over an older scan": kept} {
			for run, inRun := range map[string][]api.CodeScan{"no scan": nil, "one file": {oneFile}, "the last pass": {last}, ownScans: scans} {
				both := []string{"opengrep", "gitleaks"}
				provider := answerProvider(inRun,
					answerPass{"pass-2", "settled", []string{"opengrep"}, []api.CodeScan{last}}, answerPass{"pass-files", "settled", nil, []api.CodeScan{oneFile}},
					answerPass{"pass-1", "settled", both, scans}, answerPass{"pass-0", "settled", []string{"opengrep"}, []api.CodeScan{kept}})
				for i, hour := range []int{6, 4, 2, 0} {
					provider.Passes.(*stubPassStore).passes[i].StartedAt = first.Add(time.Duration(hour) * time.Hour).Format(time.RFC3339)
				}
				provider.Selected = func(context.Context, string) ([]string, error) { return []string{"opengrep"}, nil }
				inventory, err := runAccounting{scans: inRun}.RunInventory(t.Context(), "", scanfindings.InventoryScope{RootPath: answerRoot})
				testutil.FailErr(t, "revision", err)
				readers := answerReaders(provider, allPaths)
				for _, sql := range []string{
					"SELECT count(*) FROM scan_findings", "SELECT count(*) FROM scan_groups", "SELECT count(*) FROM scan_coverage",
					"SELECT SUM(finding_count) FROM scan_totals_for_pass('pass-2')", "SELECT SUM(open_count) FROM scan_status WHERE pass_id = 'pass-2'",
					"SELECT count(*) FROM scan_accounting('', '" + inventory.Revision + "')",
				} {
					_, res, err := recordtest.Query(t.Context(), readers, strings.Contains(sql, "scan_status"), sql)
					testutil.FailErr(t, sql, err)
					// The pass of the run's own scans still has no result of opengrep.
					lacks := run == ownScans && strings.Contains(sql, "scan_accounting") && len(scans) > 0
					if res.IncompleteEvidence != lacks {
						t.Errorf("%s, then a pass that %s, run with %s: %s lacks %v, want a gap %v", before, how, run, sql, res.Coverage, lacks)
					}
				}
			}
		}
	}
}

// Every relation tells the same about one history, also when a pass took a scan
// over from an earlier one and a workflow run holds only that scan.
func TestEveryRelationAgreesAboutOneHistory(t *testing.T) {
	const unwanted, ok, failed, running, waiting, never = "unwanted", "ok", "failed", "running", "waiting", "never began"
	first := answerScan("scan-0", "pass-1", "opengrep").CreatedAt
	at := func(id, passID, scanner string, status api.CodeScanStatus, hour int) api.CodeScan {
		s := answerScan(id, passID, scanner)
		s.Status, s.CreatedAt = status, first.Add(time.Duration(hour)*time.Hour)
		return s
	}
	only, both := []string{"opengrep"}, []string{"opengrep", "gitleaks"}
	older := at("older", "pass-1", "opengrep", api.CodeScanStatusComplete, 1)
	for gitleaks, want := range map[string]recordrelations.IncompleteReason{
		unwanted: "", ok: "", failed: recordrelations.ReasonNotCompleted, never: recordrelations.ReasonNotCompleted,
		running: recordrelations.ReasonSettling, waiting: recordrelations.ReasonSettling,
	} {
		for how, opengrep := range map[string]api.CodeScan{"took the scan over": older, "scanned again": at("again", "pass-2", "opengrep", api.CodeScanStatusComplete, 5)} {
			second := answerPass{"pass-2", "settled", both, []api.CodeScan{opengrep}}
			switch gitleaks {
			case unwanted:
				second.wanted = only
			case running, waiting:
				second.state = "running"
			}
			if status, scanned := map[string]api.CodeScanStatus{ok: api.CodeScanStatusComplete, failed: api.CodeScanStatusFailed, running: api.CodeScanStatusRunning}[gitleaks]; scanned {
				second.scans = append(second.scans, at("leaks", "pass-2", "gitleaks", status, 5))
			}
			passes := []answerPass{second, {"pass-1", "settled", only, []api.CodeScan{older}}}
			for _, repaired := range []bool{false, true} {
				lacks := want
				if repaired {
					if second.state == "running" {
						continue
					}
					lacks = ""
					passes = slices.Insert(passes, 0, answerPass{"pass-3", "settled", both, []api.CodeScan{opengrep, at("leaks-3", "pass-3", "gitleaks", api.CodeScanStatusComplete, 9)}})
				}
				for run, inRun := range map[string][]api.CodeScan{"one scan": {opengrep}, "every scan": second.scans} {
					provider := answerProvider(inRun, passes...)
					stored := provider.Passes.(*stubPassStore).passes
					for i := range stored {
						stored[i].StartedAt = first.Add(time.Duration(4*(len(stored)-1-i)) * time.Hour).Format(time.RFC3339)
					}
					inventory, err := runAccounting{scans: inRun}.RunInventory(t.Context(), "", scanfindings.InventoryScope{RootPath: answerRoot})
					testutil.FailErr(t, "revision", err)
					readers := answerReaders(provider, allPaths)
					for _, sql := range []string{
						"SELECT count(*) FROM scan_findings", "SELECT count(*) FROM scan_groups", "SELECT count(*) FROM scan_coverage",
						"SELECT count(finding_count) FROM scan_totals_for_pass('" + passes[0].id + "')",
						"SELECT count(open_count) FROM scan_status WHERE pass_id = '" + passes[0].id + "'",
						"SELECT count(*) FROM scan_accounting('', '" + inventory.Revision + "')",
					} {
						recordtest.CheckAnswers(t, readers, strings.Contains(sql, "scan_status"), []recordtest.Answer{{
							State: fmt.Sprintf("a pass that %s, gitleaks %s, repaired %t, run with %s", how, gitleaks, repaired, run), SQL: sql, Rows: 1, Lacks: lacks,
						}})
					}
				}
			}
		}
	}
}

// Every state of a scan leaves the same gap for the folder, the pass and a
// workflow run. A replaced scan is listed for the folder alone, and the scan
// that answers for it holds its place in the pass and the run.
func TestEveryStateOfAScanLeavesOneGapEverywhere(t *testing.T) {
	const complete, superseded = api.CodeScanStatusComplete, api.CodeScanStatusSuperseded
	first := answerScan("asked", "pass-1", "opengrep").CreatedAt
	at := func(id string, status api.CodeScanStatus, hour int) api.CodeScan {
		s := answerScan(id, "pass-1", "opengrep")
		s.Status, s.CreatedAt = status, first.Add(time.Duration(hour)*time.Hour)
		return s
	}
	type history struct {
		answers  api.CodeScan
		replaced []api.CodeScan
	}
	replacedBy := func(answers api.CodeScan) history {
		asked, between := at("asked", superseded, 3), at("between", superseded, 2)
		asked.ReplacementScanID, between.ReplacementScanID = "between", answers.ID
		return history{answers, []api.CodeScan{asked, between}}
	}
	histories := map[string]history{}
	for _, status := range api.AllCodeScanStatusValues() {
		if status == superseded {
			continue
		}
		histories[string(status)] = history{answers: at("asked", status, 3)}
		histories["replaced by an older one, "+string(status)] = replacedBy(at("answer", status, 1))
		histories["replaced by a newer one, "+string(status)] = replacedBy(at("answer", status, 4))
	}
	for name, h := range histories {
		for _, repaired := range []bool{false, true} {
			inPass, state := []api.CodeScan{h.answers}, "settled"
			lacks := recordrelations.ReasonNotCompleted
			if repaired {
				inPass = slices.Insert(inPass, 0, at("later", complete, 9))
			}
			if repaired || h.answers.Status == complete {
				lacks = ""
			}
			if h.answers.Status.IsActive() {
				state, lacks = "running", recordrelations.ReasonSettling
			}
			readers := answerReaders(answerProvider(inPass,
				answerPass{"pass-1", state, []string{"opengrep"}, inPass}, answerPass{"pass-outside", "settled", nil, h.replaced}), allPaths)
			asked := []string{
				"SELECT count(*) FROM scan_findings", "SELECT count(*) FROM scan_groups", "SELECT count(*) FROM scan_coverage",
				"SELECT count(finding_count) FROM scan_totals_for_pass('pass-1')", "SELECT count(open_count) FROM scan_status WHERE pass_id = 'pass-1'",
			}
			if state == "settled" {
				run, err := runAccounting{scans: inPass}.RunInventory(t.Context(), "", scanfindings.InventoryScope{RootPath: answerRoot})
				testutil.FailErr(t, "revision", err)
				asked = append(asked, "SELECT count(*) FROM scan_accounting('', '"+run.Revision+"')")
			}
			for _, sql := range asked {
				recordtest.CheckAnswers(t, readers, strings.Contains(sql, "scan_status"), []recordtest.Answer{{
					State: fmt.Sprintf("%s, scanned again %t", name, repaired), SQL: sql, Rows: 1, Lacks: lacks,
				}})
			}
		}
	}
}

// The scan that answers for a replaced one counts even where a listing was cut
// before it or a statement reached the replaced one alone.
func TestAReplacementOutsideTheListingStillAnswers(t *testing.T) {
	for status, lacks := range map[api.CodeScanStatus]recordrelations.IncompleteReason{
		api.CodeScanStatusComplete: "", api.CodeScanStatusFailed: recordrelations.ReasonNotCompleted, api.CodeScanStatusRunning: recordrelations.ReasonSettling,
	} {
		replaced, answers := answerScan("asked", "pass-2", "opengrep"), answerScan("answer", "pass-1", "opengrep")
		replaced.Status, replaced.ReplacementScanID, answers.Status = api.CodeScanStatusSuperseded, answers.ID, status
		provider := answerProvider(nil, answerPass{"pass-2", "settled", nil, []api.CodeScan{replaced}}, answerPass{"pass-1", "settled", []string{"opengrep"}, []api.CodeScan{answers}})
		reasons := func(req recordrelations.Request) []recordrelations.IncompleteReason {
			_, gaps, err := answerReaders(provider, allPaths).ScanFindings(t.Context(), req)
			testutil.FailErr(t, "scan findings", err)
			var out []recordrelations.IncompleteReason
			for _, gap := range gaps {
				out = append(out, gap.Reason)
			}
			return out
		}
		var want []recordrelations.IncompleteReason
		if lacks != "" {
			want = append(want, lacks)
		}
		if got := reasons(recordrelations.Request{Equal: map[string]any{"scan_id": "asked"}}); !slices.Equal(got, want) {
			t.Errorf("replacement %s, reached alone: lacks %v, want %v", status, got, want)
		}
		// Its own counts are of a scan that never ran.
		recordtest.CheckAnswers(t, answerReaders(provider, allPaths), false, []recordtest.Answer{{
			State: "replacement " + string(status), SQL: "SELECT count(*) FROM scan_totals('asked')", Rows: 1, Lacks: recordrelations.ReasonNotCompleted,
		}})
		provider.ScopedScanLimit = 1
		if got := reasons(recordrelations.Request{}); !slices.Equal(got, slices.Insert(want, 0, recordrelations.ReasonBudget)) {
			t.Errorf("replacement %s, listing cut: lacks %v, want the cut and %v", status, got, want)
		}
	}
}

// A failure ends as a gap once nobody owes the result, and stays one when that
// cannot be read.
func TestAnUnselectedScannerOwesNothing(t *testing.T) {
	failure := answerScan("bad", "pass-1", "gitleaks")
	failure.Status = api.CodeScanStatusFailed
	provider := answerProvider(nil, answerPass{"pass-1", "settled", []string{"opengrep", "gitleaks"}, []api.CodeScan{answerScan("ok", "pass-1", "opengrep"), failure}})
	const sql = "SELECT scan_id FROM scan_findings"
	for state, tc := range map[string]struct {
		selected []string
		err      error
		lacks    recordrelations.IncompleteReason
	}{
		"still selected":         {[]string{"gitleaks", "opengrep"}, nil, recordrelations.ReasonNotCompleted},
		"no longer selected":     {[]string{"opengrep"}, nil, ""},
		"every scanner is off":   {nil, nil, ""},
		"selection not readable": {nil, scanbase.ErrSelectionUnread, recordrelations.ReasonNotCompleted},
	} {
		provider.Selected = func(context.Context, string) ([]string, error) { return tc.selected, tc.err }
		recordtest.CheckAnswers(t, answerReaders(provider, allPaths), false, []recordtest.Answer{{State: state, SQL: sql, Lacks: tc.lacks}})
	}

	// Without any other result the folder is one that was never scanned.
	provider = answerProvider(nil, answerPass{"pass-1", "settled", []string{"gitleaks"}, []api.CodeScan{failure}})
	provider.Selected = func(context.Context, string) ([]string, error) { return []string{"opengrep"}, nil }
	recordtest.CheckAnswers(t, answerReaders(provider, allPaths), false, []recordtest.Answer{{State: "nothing else", SQL: sql, Lacks: recordrelations.ReasonNotStarted}})
}

// A pass that still runs has already lost the scanner that failed.
func TestScanStatusTellsAFailureFromWorkUnderWay(t *testing.T) {
	failure := answerScan("bad", "pass-1", "gitleaks")
	failure.Status = api.CodeScanStatusFailed
	readers := answerReaders(answerProvider(nil, answerPass{"pass-1", "running", []string{"opengrep", "gitleaks"}, []api.CodeScan{failure}}), allPaths)
	rows, gaps, err := readers.ScanStatus(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "scan status", err)
	want := []recordrelations.Incomplete{
		{Reason: recordrelations.ReasonSettling, Subject: "pass-1", Count: 1}, {Reason: recordrelations.ReasonNotCompleted, Subject: "pass-1", Count: 1},
	}
	if len(rows) == 0 || rows[0].OpenCount != nil || !slices.Equal(gaps, want) {
		t.Errorf("rows %+v, gaps %+v, want no count and %+v", rows, gaps, want)
	}
}

// Every scan relation says something about a folder in every state its scans
// can be in. An empty answer without a gap means that there is nothing.
func TestEveryScanRelationAnswersInEveryState(t *testing.T) {
	const (
		nothing, running, failed, canceled = "nothing recorded", "running", "failed", "canceled"
		pruned, hidden                     = "detail not kept", "partly hidden"
		waiting, never                     = "waiting", "ended without a scan"
		settling, noResult, unscanned      = recordrelations.ReasonSettling, recordrelations.ReasonNotCompleted, recordrelations.ReasonNotStarted
		gone, withheld                     = recordrelations.ReasonNotRetained, recordrelations.ReasonWithheld
	)
	scans := map[string]api.CodeScan{}
	for state, status := range map[string]api.CodeScanStatus{
		running: api.CodeScanStatusRunning, failed: api.CodeScanStatusFailed, canceled: api.CodeScanStatusCanceled,
		pruned: api.CodeScanStatusComplete, hidden: api.CodeScanStatusComplete,
	} {
		scan := answerScan("scan-1", "pass-1", "opengrep")
		scan.Status = status
		if status != api.CodeScanStatusComplete {
			scan.CoverageStatus = ""
		}
		scans[state] = scan
	}
	old := scans[pruned]
	old.DetailPrunedAt, old.FindingsCount, old.FindingsStored, old.FindingsByLevel = "2026-12-22T01:00:00Z", 1, new(1), map[string]int{"high": 1}
	scans[pruned] = old
	part := answerScan("scan-1", "pass-1", "opengrep",
		findingstest.Finding("r.open", api.FindingLevelHigh, "m", "a.go", 1), findingstest.Finding("r.secret", api.FindingLevelHigh, "m", "private/key.go", 1))
	part.TargetPaths = []string{"a.go", "private/key.go"}
	part.Warnings = []api.ScanWarning{{Kind: api.ScanWarningRuleParseError, File: "a.go"}, {Kind: api.ScanWarningRuleParseError, File: "private/key.go"}}
	scans[hidden] = part
	public := func(rel string) bool { return !strings.HasPrefix(rel, "private/") }

	readers := func(relation recordrelations.Name, state string) *recordrelations.Readers {
		scan, recorded := scans[state]
		if relation == recordrelations.ScanRequests {
			if state == nothing {
				return requestReaders(t, "", nil)
			}
			if state == never {
				return requestReaders(t, requests.StateFailed, nil)
			}
			if !recorded {
				return requestReaders(t, requests.StateRequested, nil)
			}
			return requestReaders(t, requests.StateStarted, &scan)
		}
		var held []api.CodeScan
		if recorded {
			held = append(held, scan)
		}
		if state == nothing {
			empty := answerProvider(nil)
			empty.Accounting = nil
			return answerReaders(empty, allPaths)
		}
		passState := "settled"
		if state == running || state == waiting {
			passState = "running"
		}
		passes := []answerPass{{"pass-1", passState, []string{"opengrep"}, held}}
		if relation == recordrelations.ScanComparison {
			passes = append(passes, answerPass{"pass-0", "settled", []string{"opengrep"}, []api.CodeScan{answerScan("scan-0", "pass-0", "opengrep")}})
		}
		provider := answerProvider(held, passes...)
		coordinator := provider.Coordinator.(*stubCoordinator)
		if recorded && scan.Status != api.CodeScanStatusComplete {
			coordinator.compareErr = map[string]error{"scan-0->scan-1": &scanbase.CompareReject{Code: policycode.ScanCompareNotComplete}}
		} else if recorded {
			provider.Passes.(*stubPassStore).passes[0].Complete = true
		}
		return answerReaders(provider, func(context.Context) (scanfindings.PathScope, error) {
			return scanfindings.PathScope{Readable: public, Restricted: true}, nil
		})
	}
	accounting := func(state string) string {
		var held []api.CodeScan
		if scan, recorded := scans[state]; recorded {
			held = append(held, scan)
		}
		run, err := runAccounting{scans: held}.RunInventory(t.Context(), "", scanfindings.InventoryScope{RootPath: answerRoot, Readable: public, Restricted: true})
		testutil.FailErr(t, "revision", err)
		return "SELECT status FROM scan_accounting('', '" + run.Revision + "')"
	}
	table := map[recordrelations.Name]map[string]recordtest.Answer{}
	for _, relation := range []recordrelations.Name{recordrelations.ScanFindings, recordrelations.ScanGroups, recordrelations.ScanCoverage, recordrelations.FindingRequirements} {
		sql := "SELECT scan_id FROM " + string(relation)
		visibleRows := 1
		if relation == recordrelations.FindingRequirements {
			visibleRows = 0 // The visible finding names no package.
		}
		table[relation] = map[string]recordtest.Answer{
			nothing: {SQL: sql, Lacks: unscanned}, waiting: {SQL: sql, Lacks: settling}, never: {SQL: sql, Lacks: noResult},
			running: {SQL: sql, Lacks: settling}, failed: {SQL: sql, Lacks: noResult}, canceled: {SQL: sql, Lacks: noResult},
			pruned: {SQL: sql, Lacks: gone}, hidden: {SQL: sql, Rows: visibleRows, Lacks: withheld},
		}
	}
	const (
		runs       = "SELECT state, target_paths FROM scan_runs"
		passes     = "SELECT state, complete FROM scan_passes"
		latest     = "SELECT state, complete FROM scan_latest_attempt"
		current    = "SELECT state, complete FROM scan_current_assessment"
		totals     = "SELECT DISTINCT state FROM scan_totals('scan-1')"
		forPass    = "SELECT DISTINCT state FROM scan_totals_for_pass('pass-1')"
		comparison = "SELECT rule_id FROM scan_comparison('scan-1', 'scan-0')"
		status     = "SELECT DISTINCT state, open_count IS NULL FROM scan_status"
	)
	// A request names its scans, whatever became of them.
	const asked = "SELECT state, scan_ids FROM scan_requests"
	table[recordrelations.ScanRequests] = map[string]recordtest.Answer{
		nothing: {SQL: asked}, waiting: {SQL: asked, Rows: 1, First: "requested|[]"}, never: {SQL: asked, Rows: 1, First: "failed|[]"},
		running: {SQL: asked, Rows: 1, First: `started|["scan-1"]`},
	}
	for _, state := range []string{failed, canceled, pruned, hidden} {
		table[recordrelations.ScanRequests][state] = recordtest.Answer{SQL: asked, Rows: 1, First: `settled|["scan-1"]`}
	}
	table[recordrelations.ScanRuns] = map[string]recordtest.Answer{
		nothing: {SQL: runs}, waiting: {SQL: runs}, never: {SQL: runs}, running: {SQL: runs, Rows: 1, First: "running|"}, failed: {SQL: runs, Rows: 1, First: "failed|"},
		canceled: {SQL: runs, Rows: 1, First: "canceled|"}, pruned: {SQL: runs, Rows: 1, First: "complete|"},
		hidden: {SQL: runs, Rows: 1, First: `complete|["a.go"]`, Lacks: withheld},
	}
	for relation, sql := range map[recordrelations.Name]string{recordrelations.ScanPasses: passes, recordrelations.ScanLatestAttempt: latest} {
		table[relation] = map[string]recordtest.Answer{
			nothing: {SQL: sql}, waiting: {SQL: sql, Rows: 1, First: "running|0"}, never: {SQL: sql, Rows: 1, First: "settled|0"},
			running: {SQL: sql, Rows: 1, First: "running|0"}, failed: {SQL: sql, Rows: 1, First: "settled|0"},
			canceled: {SQL: sql, Rows: 1, First: "settled|0"}, pruned: {SQL: sql, Rows: 1, First: "settled|1"}, hidden: {SQL: sql, Rows: 1, First: "settled|1"},
		}
	}
	// Only a complete pass is an assessment, so there is none in the first states.
	table[recordrelations.ScanCurrentAssessment] = map[string]recordtest.Answer{
		nothing: {SQL: current}, waiting: {SQL: current}, never: {SQL: current}, running: {SQL: current}, failed: {SQL: current}, canceled: {SQL: current},
		pruned: {SQL: current, Rows: 1, First: "settled|1"}, hidden: {SQL: current, Rows: 1, First: "settled|1"},
	}
	table[recordrelations.ScanTotals] = map[string]recordtest.Answer{
		nothing: {SQL: totals, Refused: policycode.ScanNotFound}, waiting: {SQL: totals, Refused: policycode.ScanNotFound}, never: {SQL: totals, Refused: policycode.ScanNotFound},
		running: {SQL: totals, Rows: 1, First: "running", Lacks: settling},
		failed:  {SQL: totals, Rows: 1, First: "failed", Lacks: noResult}, canceled: {SQL: totals, Rows: 1, First: "canceled", Lacks: noResult},
		pruned: {SQL: totals, Rows: 1, First: "complete", Lacks: gone}, hidden: {SQL: totals, Rows: 1, First: "complete", Lacks: withheld},
	}
	table[recordrelations.ScanTotalsForPass] = map[string]recordtest.Answer{
		nothing: {SQL: forPass, Refused: policycode.ScanPassNotFound}, waiting: {SQL: forPass, Rows: 1, First: "pending", Lacks: settling},
		never: {SQL: forPass, Rows: 1, First: "canceled", Lacks: noResult}, running: {SQL: forPass, Rows: 1, First: "running", Lacks: settling},
		failed: {SQL: forPass, Rows: 1, First: "failed", Lacks: noResult}, canceled: {SQL: forPass, Rows: 1, First: "canceled", Lacks: noResult},
		pruned: {SQL: forPass, Rows: 1, First: "complete", Lacks: gone}, hidden: {SQL: forPass, Rows: 1, First: "complete", Lacks: withheld},
	}
	uncompared := policycode.ScanCompareNotComplete
	table[recordrelations.ScanComparison] = map[string]recordtest.Answer{
		nothing: {SQL: comparison, Refused: policycode.ScanCompareNewNotFound}, waiting: {SQL: comparison, Refused: policycode.ScanCompareNewNotFound},
		never: {SQL: comparison, Refused: policycode.ScanCompareNewNotFound}, running: {SQL: comparison, Refused: uncompared},
		failed: {SQL: comparison, Refused: uncompared}, canceled: {SQL: comparison, Refused: uncompared},
		pruned: {SQL: comparison, Lacks: gone}, hidden: {SQL: comparison, Rows: 1, First: "r.open", Lacks: withheld},
	}
	table[recordrelations.ScanAccounting] = map[string]recordtest.Answer{
		nothing: {SQL: "SELECT status FROM scan_accounting('', 'rev-1')", Refused: policycode.ScanAccountingNotInWorkflow},
		waiting: {SQL: accounting(waiting), Lacks: settling}, never: {SQL: accounting(never), Lacks: noResult},
		running: {Never: "a workflow run is accounted for only once its scans have ended"},
		failed:  {SQL: accounting(failed), Lacks: noResult}, canceled: {SQL: accounting(canceled), Lacks: noResult},
		pruned: {SQL: accounting(pruned), Lacks: gone}, hidden: {SQL: accounting(hidden), Rows: 1, Lacks: withheld},
	}
	// A count that is not known is NULL.
	table[recordrelations.ScanStatus] = map[string]recordtest.Answer{
		nothing: {SQL: status, Lacks: unscanned}, waiting: {SQL: status, Rows: 1, First: "running|1", Lacks: settling},
		never:   {SQL: status, Rows: 1, First: "settled|1", Lacks: noResult},
		running: {SQL: status, Rows: 1, First: "running|1", Lacks: settling}, failed: {SQL: status, Rows: 1, First: "settled|1", Lacks: noResult},
		canceled: {SQL: status, Rows: 1, First: "settled|1", Lacks: noResult}, pruned: {SQL: status, Rows: 1, First: "settled|1", Lacks: gone},
		hidden: {SQL: status, Rows: 1, First: "settled|0", Lacks: withheld},
	}
	// These are the scans that the session asked for. Their count is NULL until
	// a scan completes, and again when its findings are no longer kept.
	const details = "SELECT id, finding_count IS NULL FROM scan_details"
	table[recordrelations.ScanDetails] = map[string]recordtest.Answer{
		nothing: {SQL: details}, waiting: {SQL: details}, never: {SQL: details},
		running: {SQL: details, Rows: 1, First: "scan-1|1"}, failed: {SQL: details, Rows: 1, First: "scan-1|1"},
		canceled: {SQL: details, Rows: 1, First: "scan-1|1"}, pruned: {SQL: details, Rows: 1, First: "scan-1|1", Lacks: gone},
		hidden: {SQL: details, Rows: 1, First: "scan-1|0", Lacks: withheld},
	}
	recordtest.CheckEveryState(t, []string{"scans"}, []string{nothing, waiting, never, running, failed, canceled, pruned, hidden}, table, readers)
}

// requestReaders reads one session's request, or none where state is empty.
func requestReaders(t *testing.T, state requests.State, scan *api.CodeScan) *recordrelations.Readers {
	t.Helper()
	store := testdbfixture.Open(t, "requests.db")
	testdbseed.InsertSession(t, store, "sess", testdbseed.DefaultProjectID)
	ids, fault := "[]", ""
	if scan != nil {
		testdbseed.InsertScan(t, store, scan.ID, scan.Status)
		ids = `["` + scan.ID + `"]`
	}
	if state == requests.StateFailed {
		fault = "no scanner could start"
	}
	if state != "" {
		_, err := store.ExecContext(t.Context(), `INSERT INTO scan_requests (id, session_id, categories_json, start_json, state, scan_ids_json, error, created_at)
			VALUES ('request-1', 'sess', '["sast"]', '{}', ?, ?, ?, '2026-12-22T01:00:00Z')`, string(state), ids, fault)
		testutil.FailErr(t, "insert request", err)
	}
	readers := &recordrelations.Readers{}
	(&requests.Rows{Database: store}).BindReader(readers, "sess")
	return readers
}
