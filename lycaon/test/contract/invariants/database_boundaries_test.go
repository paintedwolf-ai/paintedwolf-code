package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestDatabaseCommandBoundaries(t *testing.T) {
	t.Parallel()
	for _, fixture := range []struct{ name, path, boundary, source, bypass string }{
		{"command-session-database-proof-owner", "lycaon/internal/toolhost/command_database.go", "databaseOperation", `
package toolhost
import tc "github.com/lycaon/lycaon/internal/toolcontract"
func databaseOperation(){tc.BoundDatabaseBatch()}
`, `
func bypass(){tc.BoundDatabaseBatch()}
func stash(){_=tc.BoundDatabaseBatch}
var other=tc.BoundDatabaseBatch
`},
		{"command-managed-operand-routing", "lycaon/internal/commandprogram/evaluate_simple.go", "dispatch", `
package commandprogram
type OperandRouting interface{ DeviceOperand(int) bool }
type frame struct{}
func(frame)dispatch(r OperandRouting)bool{return r.DeviceOperand(0)}
type other struct{}
func(other) DeviceOperand(){}
func unrelated(){other{}.DeviceOperand()}
`, `
func bypass(r OperandRouting){ _=r.DeviceOperand }
func expression(){_=OperandRouting.DeviceOperand}
func indirect(r interface{DeviceOperand(int)bool}){r.DeviceOperand(0)}
`},
		{"command-database-publication-through-review", "lycaon/internal/api/sessionadmin/databases.go", "reviewSessionDatabase", `
package sessionadmin
import "github.com/lycaon/lycaon/internal/tools/native"
type Lifecycle struct{}
func(Lifecycle)reviewSessionDatabase(r native.ExecutionRevisions){r.PublishDatabaseChanges(0)}
type other struct{}
func(other)PublishDatabaseChanges(){}
func unrelated(){other{}.PublishDatabaseChanges()}
`, `
func bypass(r native.ExecutionRevisions){_=r.PublishDatabaseChanges}
func expression(){_=native.ExecutionRevisions.PublishDatabaseChanges}
func indirect(r interface{PublishDatabaseChanges(int)}){r.PublishDatabaseChanges(0)}
`},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()
			rule := invariantstest.Rule(t, forbiddencalls.Family, fixture.name)
			for _, control := range []struct {
				source string
				want   invariantstest.Outcome
				n      int
			}{
				{fixture.source, invariantstest.Passes, 0},
				{fixture.source + fixture.bypass, invariantstest.Violates, 3},
			} {
				files := map[string]string{fixture.path: control.source,
					"lycaon/internal/toolcontract/evidence.go": `package toolcontract
func BoundDatabaseBatch(){}
`,
					"lycaon/internal/tools/native/edit.go": `package native
type ExecutionRevisions struct{}
func(ExecutionRevisions)PublishDatabaseChanges(int){}
`}
				result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
				invariantstest.Expect(t, result, control.want, control.n)
				if control.want == invariantstest.Violates {
					file := strings.TrimPrefix(fixture.path, "lycaon/")
					invariantstest.ExpectSite(t, result.Violations, file, strings.Count(fixture.source, "\n")+2, file+":bypass")
				}
			}
		})
	}
}

// Each call that changes a connection's transaction or databases beside
// sqlconn.Change is found, whichever handle and form it uses.
func TestDatabaseConnectionChangesRunToTheirEnd(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "database-connection-changes-run-to-their-end")
	const door = `package sqlconn
import ("context"; "database/sql")
func Change(ctx context.Context, c *sql.Conn, statement string) { c.ExecContext(ctx, "BEGIN") }
`
	const clean = `package shell
import ("context"; "database/sql"; "github.com/lycaon/lycaon/internal/howl/internal/sqlconn")
const trigger = "CREATE TRIGGER t AFTER INSERT ON a BEGIN DELETE FROM b"
type other struct{}
func (other) ExecContext(context.Context, string) {}
func read(ctx context.Context, c *sql.Conn, name, given string) {
	sqlconn.Change(ctx, c, "ATTACH DATABASE x AS "+name)
	c.QueryContext(ctx, "SELECT 1 FROM "+name, "BEGINNING")
	c.ExecContext(ctx, trigger)
	c.ExecContext(ctx, given)
	other{}.ExecContext(ctx, "BEGIN")
}
`
	const bypass = `
const start = "PRAGMA a=1; begin"
func bypass(ctx context.Context, c *sql.Conn, db *sql.DB, tx *sql.Tx, name string) {
	c.ExecContext(ctx, "DETACH DATABASE \""+name+"\"")
	c.QueryContext(ctx, start+" IMMEDIATE")
	db.Exec("Commit")
	tx.QueryRow("SAVEPOINT "+name)
}
`
	for _, control := range []struct {
		door, source string
		want         invariantstest.Outcome
		n            int
	}{
		{door, clean, invariantstest.Passes, 0},
		{door, clean + bypass, invariantstest.Violates, 4},
		{strings.ReplaceAll(door, "Change", "Run"), strings.ReplaceAll(clean, "sqlconn.Change", "sqlconn.Run"), invariantstest.MissesAnchor, 0},
	} {
		files := map[string]string{"lycaon/internal/howl/internal/sqlconn/control.go": control.door, "lycaon/internal/howl/shell/run.go": control.source}
		result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, result, control.want, control.n)
		if control.want == invariantstest.Violates {
			file := "internal/howl/shell/run.go"
			invariantstest.ExpectSite(t, result.Violations, file, strings.Count(clean, "\n")+4, file+":bypass")
		}
	}
}

// A refusal of an operand made anywhere else, or without its reason, is found
// in each form it can be written in.
func TestOperandRefusalsDeclareTheirReason(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "operand-refusals-declare-their-reason")
	files := map[string]string{
		"lycaon/internal/policycode/codes.go":     "package policycode\ntype Code struct{ id string }\nvar CommandOperandInvalid, Other Code\n",
		"lycaon/internal/commandprogram/argv.go":  "package commandprogram\nimport \"github.com/lycaon/lycaon/internal/policycode\"\ntype ArgvError struct{ Code policycode.Code }\n",
		"lycaon/internal/toolrejection/reject.go": "package toolrejection\nimport \"github.com/lycaon/lycaon/internal/policycode\"\ntype ToolReject struct{ Code policycode.Code; Reason string }\nfunc RejectInvalidArguments(policycode.Code, map[string]any) *ToolReject { return nil }\n",
		"lycaon/internal/tools/projectpaths/operand_refusal.go": `package projectpaths
import ("github.com/lycaon/lycaon/internal/policycode"; "github.com/lycaon/lycaon/internal/toolrejection")
type PathError struct{ Code policycode.Code; Reason string }
func RefuseOperand() *toolrejection.ToolReject { return &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid} }
`,
	}
	const clean = `package native
import ("github.com/lycaon/lycaon/internal/commandprogram"; "github.com/lycaon/lycaon/internal/policycode"; "github.com/lycaon/lycaon/internal/toolrejection"; "github.com/lycaon/lycaon/internal/tools/projectpaths")
var _ = projectpaths.RefuseOperand()
var _ = &toolrejection.ToolReject{Code: policycode.Other}
var _ = toolrejection.RejectInvalidArguments(policycode.Other, nil)
var _ = &projectpaths.PathError{Code: policycode.CommandOperandInvalid, Reason: "expected"}
var _ = &projectpaths.PathError{Code: policycode.Other}
var _ commandprogram.ArgvError
`
	const bypass = `
func bypass(bound *commandprogram.ArgvError) {
	_ = &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid, Reason: "text"}
	_ = toolrejection.ToolReject{Code: bound.Code}
	_ = toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, nil)
	_ = toolrejection.RejectInvalidArguments(bound.Code, nil)
	_ = projectpaths.PathError{Code: policycode.CommandOperandInvalid}
}
`
	const producer = "lycaon/internal/tools/native/refuse.go"
	for _, control := range []struct {
		files map[string]string
		want  invariantstest.Outcome
		n     int
	}{
		{map[string]string{producer: clean}, invariantstest.Passes, 0},
		{map[string]string{producer: clean + bypass}, invariantstest.Violates, 5},
		{map[string]string{producer: clean, "lycaon/internal/commandprogram/argv.go": "package commandprogram\ntype ArgvError struct{}\n"}, invariantstest.MissesAnchor, 0},
	} {
		result := invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, control.files)), rule)
		invariantstest.Expect(t, result, control.want, control.n)
		if control.want == invariantstest.Violates {
			file := strings.TrimPrefix(producer, "lycaon/")
			invariantstest.ExpectSite(t, result.Violations, file, strings.Count(clean, "\n")+3, file+":bypass")
		}
	}
}
