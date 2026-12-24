package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/sqlschema"
)

// The rules for the code of workers hold where their results land too.
func TestWorkerRulesHoldWhereResultsLand(t *testing.T) {
	t.Parallel()
	const (
		landing = "lycaon/internal/resultlanding/land.go"
		wire    = "lycaon/pkg/api/worker.go"
		use     = "package resultlanding\nimport \"github.com/lycaon/lycaon/pkg/api\"\n"
	)
	for name, tc := range map[string]struct {
		rule            invariants.Invariant
		with            map[string]string
		passes, planted string
	}{
		"outcomes": {
			rule:    invariantstest.Rule(t, enumclosure.Family, "worker-promote-outcomes-are-emitted"),
			with:    map[string]string{wire: "package api\ntype WorkerPromotePathOutcome string\nconst WorkerPromotePathOutcomeClean WorkerPromotePathOutcome = \"clean\"\n"},
			passes:  use + "func land() any { return api.WorkerPromotePathOutcomeClean }\n",
			planted: "package resultlanding\n",
		},
		"reasons": {
			rule: invariantstest.Rule(t, enumclosure.Family, "worker-promote-reasons-are-referenced"),
			with: map[string]string{
				wire:                             "package api\nconst WorkerPromoteReasonConflict = \"conflict\"\n",
				"lycaon/internal/worker/job.go":  "package worker\n",
				"lycaon/internal/session/run.go": "package session\n",
			},
			passes:  use + "func land() any { return api.WorkerPromoteReasonConflict }\n",
			planted: "package resultlanding\n",
		},
		"flushes": {
			rule:    invariantstest.Rule(t, forbiddencalls.Family, "view-path-consumers-flush-through-fssync"),
			with:    map[string]string{"lycaon/internal/fssync/sync.go": "package fssync\n"},
			passes:  "package resultlanding\n",
			planted: "package resultlanding\nimport \"os\"\nfunc land(f *os.File) { _ = f.Sync() }\n",
		},
		"queries": {
			rule:    invariantstest.Rule(t, sqlschema.Family, "store-layer-has-no-hand-written-sql"),
			with:    map[string]string{"lycaon/internal/db/db.go": "package db\n"},
			passes:  "package resultlanding\n",
			planted: "package resultlanding\nimport (\n\t\"context\"\n\t\"database/sql\"\n)\nfunc land(ctx context.Context, d *sql.DB) { _, _ = d.ExecContext(ctx, `DELETE FROM worker_jobs`) }\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for body, want := range map[string]invariantstest.Outcome{tc.passes: invariantstest.Passes, tc.planted: invariantstest.Violates} {
				files := invariantstest.With(tc.with, map[string]string{landing: body})
				invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), tc.rule), want, 0)
			}
		})
	}
}
