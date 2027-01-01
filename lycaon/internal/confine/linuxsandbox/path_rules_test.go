package linuxsandbox

import (
	"testing"

	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/pkg/pathglob/pathglobtest"
)

func TestPathRulesHoldWhatTheSharedTableCovers(t *testing.T) {
	t.Parallel()
	for _, tc := range pathglobtest.Covers() {
		f := newCreationFloors(Filesystem{WriteRoots: []string{"/"}, PathRules: []pathrule.Rule{{Below: tc.Below, Pattern: tc.Pattern}}})
		for _, kind := range []creation{createEntry, createDirectory, renameSource, placeEntry} {
			if got := f.refuses(kind, tc.Path); got != tc.Want {
				t.Errorf("rule %q below %q refuses %q for change %d = %v, want %v", tc.Pattern, tc.Below, tc.Path, kind, got, tc.Want)
			}
		}
		if got := f.ruleHolds(tc.Path, pathrule.Read); got != tc.Want {
			t.Errorf("rule %q below %q keeps %q from being read = %v, want %v", tc.Pattern, tc.Below, tc.Path, got, tc.Want)
		}
	}
}

func TestPathRulesOpenOnlyWhatWasApproved(t *testing.T) {
	t.Parallel()
	f := newCreationFloors(Filesystem{WriteRoots: []string{"/p"}, PathRules: []pathrule.Rule{
		{Below: "/", Pattern: "/p/asked", Reads: []string{"/p/asked/read"}, Writes: []string{"/p/asked/written"}, WriteEntries: []string{"/p/asked/entry"}},
		{Below: "/", Pattern: "/p/asked/written/denied"},
	}})
	for _, tc := range []struct {
		path        string
		read, write bool
	}{
		{"/p/asked/other", false, false},
		{"/p/asked/read", true, false},
		{"/p/asked/reader", false, false},
		{"/p/asked/written/below", true, true},
		{"/p/asked/entry", true, true},
		{"/p/asked/entry/below", false, false},
		{"/p/asked/written/denied", false, false},
		{"/p/free", true, true},
	} {
		if read, write := !f.ruleHolds(tc.path, pathrule.Read), !f.ruleHolds(tc.path, pathrule.Write); read != tc.read || write != tc.write {
			t.Errorf("%s: read %v, write %v; want %v, %v", tc.path, read, write, tc.read, tc.write)
		}
	}
}

// The kernel does not spell a folder deeper than one page, so a rule that
// could still match there holds.
func TestPathRulesHoldBelowAFolderThatCannotBeSpelled(t *testing.T) {
	t.Parallel()
	f := newCreationFloors(Filesystem{PathRules: []pathrule.Rule{{Below: "/", Pattern: "/p/**/.env"}}})
	if !f.ruleHolds("/p/a/"+unspelledFolder+"/name", pathrule.Read) || f.ruleHolds("/q/a/"+unspelledFolder+"/name", pathrule.Read) {
		t.Fatal("a folder that cannot be spelled must be held exactly where the rule could match")
	}
}

func TestPlanRefusesAPathRuleItCannotRead(t *testing.T) {
	t.Parallel()
	for _, rule := range []pathrule.Rule{{Below: "/", Pattern: ""}, {Below: "p", Pattern: "a"}, {Below: "/p/../q", Pattern: "a"}} {
		plan := Plan{Version: PlanVersion, Network: Network{Mode: NetworkDeny}, Filesystem: Filesystem{PathRules: []pathrule.Rule{rule}}}
		if plan.Validate() == nil {
			t.Errorf("plan accepted %+v", rule)
		}
	}
}
