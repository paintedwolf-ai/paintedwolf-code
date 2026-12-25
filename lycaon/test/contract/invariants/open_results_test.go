package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/sqlschema"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabtype"
)

const (
	mergeStates = `name: WorkerMergeStatus
values:
  - {id: pending, groups: [in_flight, unclaimed]}
  - {id: applying, groups: [in_flight]}
  - {id: rebasing, groups: [in_flight, unclaimed]}
  - {id: merged, groups: [available]}
`
	mergeStateTypes = `package api

type WorkerMergeStatus string

const (
	WorkerMergeStatusPending  WorkerMergeStatus = "pending"
	WorkerMergeStatusApplying WorkerMergeStatus = "applying"
	WorkerMergeStatusRebasing WorkerMergeStatus = "rebasing"
	WorkerMergeStatusMerged   WorkerMergeStatus = "merged"
)

func (s WorkerMergeStatus) IsUnclaimed() bool {
	return s == WorkerMergeStatusPending || s == WorkerMergeStatusRebasing
}

type WorkerStatus string

const (
	WorkerStatusPending WorkerStatus = "pending"
	WorkerStatusRunning WorkerStatus = "running"
)
`
)

// openResultTree is a repository whose one decision on a result is the given one.
func openResultTree(files map[string]string) map[string]string {
	tree := map[string]string{
		"docs/openapi/vocab/WorkerMergeStatus.yaml": mergeStates,
		"lycaon/pkg/api/enums.generated.go":         mergeStateTypes,
		"lycaon/cmd/stub/stub.go":                   "package main\n\nfunc main() {}\n",
		invariants.SchemaPath:                       "CREATE TABLE worker_jobs (id TEXT, merge_status TEXT);\n",
	}
	for name, text := range files {
		tree[name] = text
	}
	return tree
}

func TestDecisionsOnOpenResultsAskForTheGroup(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Bare(invariantstest.Rule(t, vocabtype.Family, "open-results-are-asked-for-as-a-group"))
	for name, tc := range map[string]struct {
		line    string
		refused bool
	}{
		"the group":               {"open := s.IsUnclaimed(); _ = open", false},
		"another state":           {"open := s == api.WorkerMergeStatusApplying; _ = open", false},
		"another vocabulary":      {"open := w == api.WorkerStatusPending; _ = open", false},
		"a write":                 {"s = api.WorkerMergeStatusPending", false},
		"a typed write":           {"write(string(api.WorkerMergeStatusPending))", false},
		"a new list":              {"made := make([]any, len(text)); _ = made", false},
		"a case for all":          {"switch s { case api.WorkerMergeStatusPending, api.WorkerMergeStatusRebasing: }", false},
		"a comparison":            {"open := s == api.WorkerMergeStatusPending; _ = open", true},
		"a comparison of text":    {"open := text == string(api.WorkerMergeStatusPending); _ = open", true},
		"a case for one":          {"switch s { case api.WorkerMergeStatusRebasing: }", true},
		"a lookup":                {"n := count[api.WorkerMergeStatusPending]; _ = n", true},
		"a list of some":          {"list := []api.WorkerMergeStatus{api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying}; _ = list", true},
		"a query argument":        {"query(text, string(api.WorkerMergeStatusPending))", true},
		"a joined query argument": {"args = append(args, string(api.WorkerMergeStatusPending)); query(text, args...)", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tree := openResultTree(map[string]string{"lycaon/internal/sample/sample.go": `package sample

import "github.com/lycaon/lycaon/pkg/api"

func query(string, ...any) {}
func write(string)         {}

func decide(s api.WorkerMergeStatus, w api.WorkerStatus, text string, args []any, count map[api.WorkerMergeStatus]int) {
	` + tc.line + `
}
`})
			res := invariants.Evaluate(invariantstest.Fixture(t, tree), rule)
			if !tc.refused {
				invariantstest.Expect(t, res, invariantstest.Passes, 0)
				return
			}
			invariantstest.Expect(t, res, invariantstest.Violates, 1)
			invariantstest.ExpectSite(t, res.Violations, "internal/sample/sample.go", 9, "internal/sample/sample.go:decide")
		})
	}
}

func TestQueriesForOpenResultsListTheGroup(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, sqlschema.Family, "open-results-are-queried-as-a-group")
	group := `SELECT id FROM worker_jobs WHERE merge_status IN (
    -- codegen:WorkerMergeStatus.unclaimed:start
    'pending', 'rebasing'
    -- codegen:WorkerMergeStatus.unclaimed:end
);
`
	for name, tc := range map[string]struct {
		sql     string
		refused bool
	}{
		"the group":             {group, false},
		"another state":         {"SELECT id FROM worker_jobs WHERE merge_status = 'applying';", false},
		"a write":               {"UPDATE worker_jobs SET id = 'x', merge_status = 'pending' WHERE id = ?;", false},
		"a write of any state":  {"UPDATE worker_jobs SET merge_status = ? WHERE id = ?;", false},
		"one state":             {"SELECT id FROM worker_jobs WHERE status = 'complete' AND merge_status = 'pending';", true},
		"one state of a join":   {"SELECT w.id FROM worker_jobs w WHERE COALESCE(w.merge_status, '') != 'rebasing';", true},
		"a state after a write": {"UPDATE worker_jobs SET id = 'x' WHERE merge_status = 'pending';", true},
		"a bound value":         {"SELECT id FROM worker_jobs WHERE merge_status = ?;", true},
		"a generated one":       {strings.ReplaceAll(strings.ReplaceAll(group, ".unclaimed", "=pending"), ", 'rebasing'", ""), true},
		"a case for each state": {"SELECT CASE merge_status WHEN 'pending' THEN 1 END FROM worker_jobs;", true},
		"an index over one":     {"CREATE INDEX open ON worker_jobs(id) WHERE merge_status = 'pending';", true},
	} {
		for place, tree := range map[string]map[string]string{
			"file": {"lycaon/internal/db/queries/a.sql": tc.sql},
			"go":   {"lycaon/internal/sample/a.go": "package sample\n\nconst statement = `" + tc.sql + "`\n"},
		} {
			t.Run(name+"/"+place, func(t *testing.T) {
				t.Parallel()
				res := invariants.Evaluate(invariantstest.Fixture(t, openResultTree(tree)), rule)
				if !tc.refused {
					invariantstest.Expect(t, res, invariantstest.Passes, 0)
					return
				}
				invariantstest.Expect(t, res, invariantstest.Violates, 1)
			})
		}
	}
}
