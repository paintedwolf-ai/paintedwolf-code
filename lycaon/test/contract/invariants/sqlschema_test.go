package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/sqlschema"
)

const peopleSchema = `PRAGMA foreign_keys = ON;
CREATE TABLE people (id TEXT PRIMARY KEY) STRICT;
CREATE TABLE notes (
    id TEXT PRIMARY KEY,
    author_person_id TEXT NOT NULL REFERENCES people(id)
) STRICT;
CREATE INDEX idx_notes_author ON notes(author_person_id);
`

// The family invariantstest.Fails on each kind of drift, shown on rows over the live
// schema.
func TestSQLSchemaFailsClosed(t *testing.T) {
	t.Parallel()
	columns := invariantstest.Rule(t, sqlschema.Family, "person-columns-are-keyed-constrained-and-indexed")
	actors := invariantstest.Bare(invariantstest.Rule(t, sqlschema.Family, "person-actor-vocabulary-names-the-person"))
	actors.Exempt = []invariants.Exemption{{Key: "retired_table", Reason: "fixture"}}
	tree := func(schema string) map[string]string {
		return map[string]string{invariants.SchemaPath: schema}
	}
	for name, tc := range map[string]struct {
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {rule: columns, files: tree(peopleSchema), want: invariantstest.Passes},
		"seeded violation": {rule: columns, files: tree(`CREATE TABLE people (id TEXT PRIMARY KEY) STRICT;
CREATE TABLE notes (id TEXT PRIMARY KEY, author_person_id TEXT NOT NULL REFERENCES people(id)) STRICT;
`), want: invariantstest.Violates},
		"renamed anchor":  {rule: columns, files: map[string]string{"lycaon/internal/db/store.sql": peopleSchema}, want: invariantstest.MissesAnchor},
		"stale exemption": {rule: actors, files: tree(peopleSchema), want: invariantstest.StaleExemption},
		"empty corpus":    {rule: columns, files: tree("PRAGMA foreign_keys = ON;\n"), want: invariantstest.Fails},
		"unparsable file": {rule: columns, files: tree("CREATE TABLE people (id TEXT PRIMARY KEY\n"), want: invariantstest.Fails},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule), tc.want, 1)
		})
	}
}

func TestEnumColumnsMatchGoCatchesIncorrectSQLMember(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, sqlschema.Family, "enum-columns-match-go")
	const goPkg = `package demo

type Kind string

const (
	KindAlpha Kind = "alpha"
	KindBeta  Kind = "beta"
)
`
	for name, tc := range map[string]struct {
		schema    string
		want      invariantstest.Outcome
		wantCount int
	}{
		"clean": {
			schema:    "CREATE TABLE items (kind TEXT NOT NULL CHECK (kind IN (\n    -- values:internal/demo.Kind\n    'alpha', 'beta'\n))) STRICT;\n",
			want:      invariantstest.Passes,
			wantCount: 0,
		},
		"incorrect sql member": {
			schema:    "CREATE TABLE items (kind TEXT NOT NULL CHECK (kind IN (\n    -- values:internal/demo.Kind\n    'alpha', 'bogus'\n))) STRICT;\n",
			want:      invariantstest.Violates,
			wantCount: 2,
		},
		"missing sql member": {
			schema:    "CREATE TABLE items (kind TEXT NOT NULL CHECK (kind IN (\n    -- values:internal/demo.Kind\n    'alpha'\n))) STRICT;\n",
			want:      invariantstest.Violates,
			wantCount: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{
				"lycaon/go.mod":                 "module github.com/lycaon/lycaon\n\ngo 1.26\n",
				"lycaon/internal/demo/types.go": goPkg,
				invariants.SchemaPath:           tc.schema,
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, tc.wantCount)
		})
	}
}

func TestEnumColumnsMatchGoCatchesDroppingOneValuesMarker(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, sqlschema.Family, "enum-columns-match-go")
	const apiPkg = `package api

type SessionPosture string
const (
	SessionPostureSpec        SessionPosture = "spec"
	SessionPostureBuild       SessionPosture = "build"
	SessionPostureOrchestrate SessionPosture = "orchestrate"
	SessionPostureVet         SessionPosture = "vet"
)

type ExecutionTarget string
const (
	ExecutionTargetLocal  ExecutionTarget = "local"
	ExecutionTargetRunner ExecutionTarget = "runner"
)

type SpawnReason string
const (
	SpawnReasonInitial      SpawnReason = "initial"
	SpawnReasonRetry        SpawnReason = "retry"
	SpawnReasonHumanRequest SpawnReason = "human_request"
	SpawnReasonCloseout     SpawnReason = "closeout"
)

type CodeScanStatus string
const (
	CodeScanStatusPending    CodeScanStatus = "pending"
	CodeScanStatusRunning    CodeScanStatus = "running"
	CodeScanStatusComplete   CodeScanStatus = "complete"
	CodeScanStatusFailed     CodeScanStatus = "failed"
	CodeScanStatusTimedOut   CodeScanStatus = "timed_out"
	CodeScanStatusCanceled   CodeScanStatus = "canceled"
	CodeScanStatusSuperseded CodeScanStatus = "superseded"
)
`
	const allMarkedSchema = `CREATE TABLE IF NOT EXISTS sessions (
    id TEXT PRIMARY KEY,
    posture TEXT NOT NULL CHECK (posture IN (
        -- values:pkg/api.SessionPosture
        'spec', 'build', 'orchestrate', 'vet'
    ))
) STRICT;
CREATE TABLE IF NOT EXISTS worker_jobs (
    id TEXT PRIMARY KEY,
    execution_target TEXT NOT NULL CHECK (execution_target IN (
        -- values:pkg/api.ExecutionTarget
        'local', 'runner'
    )),
    spawn_reason TEXT CHECK (spawn_reason IS NULL OR spawn_reason IN (
        -- values:pkg/api.SpawnReason
        'initial', 'retry', 'human_request', 'closeout'
    ))
) STRICT;
CREATE TABLE IF NOT EXISTS code_scans (
    id TEXT PRIMARY KEY,
    status TEXT NOT NULL CHECK (status IN (
        -- values:pkg/api.CodeScanStatus
        'pending', 'running', 'complete', 'failed', 'timed_out', 'canceled', 'superseded'
    ))
) STRICT;
`
	baseFiles := func(schema string) map[string]string {
		return map[string]string{
			"lycaon/go.mod":           "module github.com/lycaon/lycaon\n\ngo 1.26\n",
			"lycaon/pkg/api/types.go": apiPkg,
			invariants.SchemaPath:     schema,
		}
	}

	t.Run("all four marked", func(t *testing.T) {
		t.Parallel()
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, baseFiles(allMarkedSchema)), rule), invariantstest.Passes, 0)
	})
	for _, marker := range []string{
		"-- values:pkg/api.SessionPosture",
		"-- values:pkg/api.ExecutionTarget",
		"-- values:pkg/api.SpawnReason",
		"-- values:pkg/api.CodeScanStatus",
	} {
		t.Run("drop "+marker, func(t *testing.T) {
			t.Parallel()
			dropped := strings.Replace(allMarkedSchema, "        "+marker+"\n", "", 1)
			if dropped == allMarkedSchema {
				t.Fatalf("failed to remove marker %q from fixture", marker)
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, baseFiles(dropped)), rule), invariantstest.Violates, 1)
		})
	}
}
