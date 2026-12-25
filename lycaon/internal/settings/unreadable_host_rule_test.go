package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostscope"
	"github.com/lycaon/lycaon/internal/testutil"
)

const unreadableHostSettings = `approval_posture: balanced
rules:
  - category: host
    pattern: blocked.example
    effect: deny
  - category: host
    pattern: 192.0.2.010
    effect: deny
grants:
  - id: odd-host
    category: host
    pattern: 0x7f.1
    title: Allow host
    scope: device
`

// A saved rule that names no host stays in the file, is reported, and does not
// stop another setting from being saved. A saved approval like it covers nothing.
func TestSavedHostsThatCannotBeReadAreKeptAndReported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approvals.yaml")
	testutil.FailErr(t, "write approvals", os.WriteFile(path, []byte(unreadableHostSettings), 0o600))
	store, err := NewApprovalStoreAt(path)
	testutil.FailErr(t, "load approvals", err)
	rejected := store.DeviceRejected()
	if len(rejected) != 1 || rejected[0].Entry != "rules[1]" || !strings.Contains(rejected[0].Detail, "192.0.2.010") {
		t.Fatalf("reported rules = %+v", rejected)
	}

	saved := store.OverlayRules()
	for _, rule := range saved {
		testutil.FailErr(t, "accept a saved rule back", store.ValidateDeviceRule(rule))
	}
	odd := ApprovalRule{Category: ApprovalCategoryHost, Pattern: "0x7f.2", Effect: ApprovalEffectDeny}
	if err := store.ValidateDeviceRule(odd); err == nil {
		t.Fatal("a new rule that names no host was accepted")
	}
	testutil.FailErr(t, "save another setting", store.PutGlobal(ApprovalConfig{Rules: saved, Grants: store.GlobalGrants(), Posture: "strict"}))
	reopened, err := NewApprovalStoreAt(path)
	testutil.FailErr(t, "reload approvals", err)
	if len(reopened.OverlayRules()) != 2 || len(reopened.DeviceRejected()) != 1 {
		t.Fatalf("rules after a save = %+v", reopened.OverlayRules())
	}

	grants := reopened.GlobalGrants()
	if len(grants) != 1 || !grants[0].Unavailable {
		t.Fatalf("saved approvals = %+v", grants)
	}
	host, err := hostscope.ParseHost("127.0.0.1")
	testutil.FailErr(t, "parse host", err)
	if hitl.HostSubjectFromPattern(grants[0].Pattern).Matches(host, 443, false) {
		t.Fatal("an approval that names no host covers a connection")
	}
}

func TestProjectRuleThatNamesNoHostIsReported(t *testing.T) {
	overlay := applyProjectApprovalsFile(projectApprovalsFile{Rules: []ApprovalRule{
		{Category: ApprovalCategoryHost, Pattern: "192.0.2.010", Effect: ApprovalEffectDeny},
		{Category: ApprovalCategoryHost, Pattern: "192.0.2.10", Effect: ApprovalEffectDeny},
	}})
	if len(overlay.Config.Rules) != 1 || len(overlay.Rejected) != 1 || overlay.Rejected[0].Code != ProjectApprovalsInvalidEntry {
		t.Fatalf("project approvals = %+v", overlay)
	}
}

// A rule and an approval read a host alike.
func TestHostRulesAndApprovalsShareOneSpelling(t *testing.T) {
	spellings := []string{"192.0.2.10", "::ffff:192.0.2.10", "64:ff9b::c000:20a"}
	for _, written := range spellings {
		rules := []ApprovalRule{{Category: ApprovalCategoryHost, Pattern: written, Effect: ApprovalEffectDeny}}
		for _, reached := range spellings {
			host, err := hostscope.ParseHost(reached)
			testutil.FailErr(t, "parse "+reached, err)
			if rule, ok := EvaluateHostRule(rules, host); !ok || rule.Pattern != written {
				t.Errorf("deny for %q does not hold for %q", written, reached)
			}
			if !hitl.HostSubjectFromPattern(written).Matches(host, 443, false) {
				t.Errorf("approval for %q does not hold for %q", written, reached)
			}
		}
	}
}
