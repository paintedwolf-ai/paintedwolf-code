package settingstest

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Gate is an approval gate with these rules on the device and nothing approved.
func Gate(tb testing.TB, rules ...settings.ApprovalRule) hitl.ApprovalGate {
	tb.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(tb.TempDir(), "approvals.yaml"))
	testutil.FailErr(tb, "open approvals", err)
	testutil.FailErr(tb, "save the rules", store.PutGlobal(settings.ApprovalConfig{Rules: rules}))
	return settings.NewRuleApprovalGate(store, EmptySources())
}
