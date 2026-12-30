package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestScanSnapshotFixtureOwnership(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "scan-snapshot-fixtures-own-watcher-lifetime")
	files := map[string]string{
		"lycaon/internal/sourcesnapshot/store.go": `package sourcesnapshot
func New() {}
`,
		"lycaon/internal/testutil/snapshottest/store.go": `package snapshottest
import "github.com/lycaon/lycaon/internal/sourcesnapshot"
func Open() { sourcesnapshot.New() }
`,
		"lycaon/internal/scan/cadence/fixture_test.go": `package cadence
import "github.com/lycaon/lycaon/internal/testutil/snapshottest"
func fixture() { snapshottest.Open() }
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)

	const direct = "internal/scan/execution/fixture_test.go"
	const indirect = "internal/testutil/scantest/store.go"
	files["lycaon/"+direct] = `package execution_test
import snapshot "github.com/lycaon/lycaon/internal/sourcesnapshot"
func Open() { snapshot.New() }
`
	files["lycaon/"+indirect] = `package scantest
import "github.com/lycaon/lycaon/internal/sourcesnapshot"
var create = sourcesnapshot.New
`
	result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 2)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+direct, 3, 24, invariants.ID{Call: "check", Finding: "violation", Key: direct + ":Open"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+indirect, 3, 29, invariants.ID{Call: "check", Finding: "violation", Key: indirect + ":<package>"})
}
