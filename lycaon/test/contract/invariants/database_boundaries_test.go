package invariants_test

import (
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestDatabaseCommandBoundaries(t *testing.T) {
	corpus, err := invariants.Shared()
	contractcheck.FailErr(t, "invariants.Shared failed", err)
	for _, fixture := range []struct{ name, path, boundary, source, bypass string }{
		{"command-session-database-proof-owner", "lycaon/internal/toolhost/bind.go", "databaseOperation", `
package toolhost
import tc "github.com/lycaon/lycaon/internal/toolcontract"
func databaseOperation(){tc.BoundDatabaseBatch()}
`, `
func bypass(){tc.BoundDatabaseBatch()}
func stash(){_=tc.BoundDatabaseBatch}
var other=tc.BoundDatabaseBatch
`},
		{"command-managed-operand-routing", "lycaon/internal/commandprogram/eval.go", "dispatch", `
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
		{"command-database-publication-through-review", "lycaon/internal/api/sessionadmin/review.go", "reviewSessionDatabase", `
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
			rule := invariantstest.Rule(t, forbiddencalls.Family, fixture.name)
			invariantstest.Expect(t, invariants.Evaluate(corpus, rule), invariantstest.Passes, 0)
			for _, control := range []struct {
				source string
				want   invariantstest.Outcome
				n      int
			}{
				{fixture.source, invariantstest.Passes, 0},
				{fixture.source + fixture.bypass, invariantstest.Violates, 3},
				{strings.ReplaceAll(fixture.source, fixture.boundary, "removed"), invariantstest.MissesAnchor, 0},
			} {
				files := map[string]string{fixture.path: control.source,
					"lycaon/internal/toolcontract/evidence.go": `package toolcontract
func BoundDatabaseBatch(){}
`,
					"lycaon/internal/tools/native/edit.go": `package native
type ExecutionRevisions struct{}
func(ExecutionRevisions)PublishDatabaseChanges(int){}
`}
				invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), control.want, control.n)
			}
		})
	}
}
