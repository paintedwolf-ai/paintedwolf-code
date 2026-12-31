package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestApprovalPlaneCatchesConstAndIndirectDenies(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "approval-plane-has-no-system-deny")
	rule.Exempt = nil
	base := map[string]string{
		"lycaon/internal/gate/verdict.go": `package gate
type Verdict string
const (
	Ask Verdict = "ask"
	Silent Verdict = "silent"
)
`,
		"lycaon/internal/hitl/result.go": `package hitl
type ApprovalResult struct { Denied bool }
`,
	}
	for _, tc := range []struct {
		name string
		code string
		want invariantstest.Outcome
	}{
		{
			name: "const folded true in literal",
			code: `package x
import "github.com/lycaon/lycaon/internal/hitl"
const deny = true
func f() hitl.ApprovalResult { return hitl.ApprovalResult{Denied: deny} }
`,
			want: invariantstest.Violates,
		},
		{
			name: "indirect field assignment",
			code: `package x
import "github.com/lycaon/lycaon/internal/hitl"
func f() hitl.ApprovalResult { var r hitl.ApprovalResult; r.Denied = !false; return r }
`,
			want: invariantstest.Violates,
		},
		{
			name: "false deny passes",
			code: `package x
import "github.com/lycaon/lycaon/internal/hitl"
func f() hitl.ApprovalResult { return hitl.ApprovalResult{Denied: false} }
`,
			want: invariantstest.Passes,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{
				"lycaon/internal/gate/verdict.go": base["lycaon/internal/gate/verdict.go"],
				"lycaon/internal/hitl/result.go":  base["lycaon/internal/hitl/result.go"],
				"lycaon/internal/x/check.go":      tc.code,
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, 0)
		})
	}
}

func TestDatabaseConnectionsChecksOnlyQueryOperand(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "database-connection-changes-run-to-their-end")
	for _, tc := range []struct {
		name string
		stmt string
		want invariantstest.Outcome
	}{
		{"bound value COMMIT allowed", `_, _ = db.ExecContext(ctx, "SELECT ?", "COMMIT")`, invariantstest.Passes},
		{"quoted string COMMIT allowed", `_, _ = db.ExecContext(ctx, "SELECT 'COMMIT'")`, invariantstest.Passes},
		{"commented BEGIN allowed", `_, _ = db.ExecContext(ctx, "-- BEGIN\nSELECT 1")`, invariantstest.Passes},
		{"actual BEGIN after comment violates", `_, _ = db.ExecContext(ctx, "/* c */ BEGIN")`, invariantstest.Violates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{
				"lycaon/internal/howl/internal/sqlconn/change.go": "package sqlconn\nfunc Change() {}\n",
				"lycaon/internal/howl/run.go": `package howl
import (
	"context"
	"database/sql"
)
func run(ctx context.Context, db *sql.DB) { ` + tc.stmt + ` }
`,
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, 0)
		})
	}
}

func TestOperandRefusalsRejectEmptyReasonAndAliasedCode(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "operand-refusals-declare-their-reason")
	base := map[string]string{
		"lycaon/internal/policycode/codes.go": `package policycode
type Code string
const CommandOperandInvalid Code = "COMMAND_OPERAND_INVALID"
`,
		"lycaon/internal/tools/projectpaths/operand_refusal.go": `package projectpaths
import "github.com/lycaon/lycaon/internal/policycode"
type PathError struct { Code policycode.Code; Reason string }
func RefuseOperand() {}
`,
		"lycaon/internal/commandprogram/argv.go": `package commandprogram
import "github.com/lycaon/lycaon/internal/policycode"
type ArgvError struct { Code policycode.Code }
`,
		"lycaon/internal/toolrejection/reject.go": `package toolrejection
import "github.com/lycaon/lycaon/internal/policycode"
type ToolReject struct { Code policycode.Code }
func RejectInvalidArguments(policycode.Code) {}
`,
	}
	for _, tc := range []struct {
		name string
		code string
		want invariantstest.Outcome
	}{
		{
			name: "empty reason violates",
			code: `package x
import (
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)
func f() any { return projectpaths.PathError{Code: policycode.CommandOperandInvalid, Reason: ""} }
`,
			want: invariantstest.Violates,
		},
		{
			name: "aliased code without reason violates",
			code: `package x
import (
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)
const bad = policycode.CommandOperandInvalid
func f() any { return projectpaths.PathError{Code: bad} }
`,
			want: invariantstest.Violates,
		},
		{
			name: "non-empty reason passes",
			code: `package x
import (
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)
func f() any { return projectpaths.PathError{Code: policycode.CommandOperandInvalid, Reason: "missing path"} }
`,
			want: invariantstest.Passes,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{}
			for k, v := range base {
				files[k] = v
			}
			files["lycaon/internal/x/check.go"] = tc.code
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, 0)
		})
	}
}

func TestForbiddenQueryKeyViaVariable(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "api-handlers-use-no-forbidden-query-keys")
	files := map[string]string{
		"lycaon/internal/api/handler.go": `package api
import "net/http"
func handle(r *http.Request) string {
	q := r.URL.Query()
	return q.Get("project")
}
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Violates, 1)
}

func TestWorkerPathCopyTrimViolates(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-paths-keep-their-spelling")
	files := map[string]string{
		"lycaon/internal/layeredfs/path.go":            "package layeredfs\ntype QualifiedPath struct{ Rel string }\n",
		"lycaon/internal/worker/promote.go":            "package worker\ntype promoteMutation struct{ path string }\n",
		"lycaon/internal/repochange/change.go":         "package repochange\ntype WorktreeChange struct{ Path string }\n",
		"lycaon/internal/coordinationrecords/entry.go": "package coordinationrecords\ntype OverlayPathEntry struct{ Path string }\n",
		"lycaon/internal/sandbox/survey.go":            "package sandbox\ntype SurveyEntry struct{ Rel string }\n",
		"lycaon/internal/sourcecatalog/entry.go":       "package sourcecatalog\ntype Entry struct{ Path, Parent string }\n",
		"lycaon/internal/sourcefeed/change.go":         "package sourcefeed\ntype Change struct{ Path, FromPath string }\n",
		"lycaon/internal/sourceledger/loc.go":          "package sourceledger\ntype RecordLocation struct{ Path, FromPath string }\ntype TrackInput struct{ Path string }\ntype HeldEdit struct{ Path string }\n",
		"lycaon/internal/editordoc/path.go":            "package editordoc\ntype PathRef struct{ Path string }\ntype PromotedDocumentSync struct{ Path string }\n",
		"lycaon/pkg/pathglob/rel.go":                   "package pathglob\nfunc NormalizeRel(rel string) string { return rel }\n",
		"lycaon/internal/worker/trim_copy.go": `package worker
import "strings"
func bad(m promoteMutation) string {
	p := m.path
	return strings.TrimSpace(p)
}
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Violates, 1)
}
