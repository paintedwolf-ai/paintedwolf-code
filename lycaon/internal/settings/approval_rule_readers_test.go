package settings_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The device file, a save, a project file and the settings request agree on
// which rule is complete, and none of them loses one that is not.
func TestEveryReaderAgreesOnACompleteApprovalRule(t *testing.T) {
	values := []string{"", " ", "tool", " tool ", "ask", " ask ", "fetch_url"}
	for _, category := range values {
		for _, pattern := range values {
			for _, effect := range values {
				rule := settings.ApprovalRule{Category: settings.ApprovalCategory(category), Pattern: pattern, Effect: settings.ApprovalEffect(effect)}
				complete := settings.ValidatePolicyRules([]settings.ApprovalRule{rule}) == nil
				file := fmt.Appendf(nil, "rules:\n  - {category: %q, pattern: %q, effect: %q}\n", category, pattern, effect)

				device := filepath.Join(t.TempDir(), "approvals.yaml")
				testutil.FailErr(t, "write device rules", os.WriteFile(device, file, 0o600))
				loaded, err := settings.NewApprovalStoreAt(device)
				if (err == nil) != complete {
					t.Errorf("%+v: device file loads with %v, want complete = %v", rule, err, complete)
				}
				if err == nil && len(loaded.OverlayRules()) != 1 {
					t.Errorf("%+v: the device file's rule was dropped", rule)
				}

				saved, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
				testutil.FailErr(t, "open empty approvals", err)
				if err := saved.PutGlobal(settings.ApprovalConfig{Rules: []settings.ApprovalRule{rule}}); (err == nil) != complete {
					t.Errorf("%+v: save answers %v, want complete = %v", rule, err, complete)
				}

				project := t.TempDir()
				overlay := filepath.Join(project, settingsoverlay.DirName())
				testutil.FailErr(t, "create overlay", os.MkdirAll(overlay, 0o755))
				testutil.FailErr(t, "write project rules", os.WriteFile(filepath.Join(overlay, settingsoverlay.BasenameApprovals), file, 0o600))
				if rejected := saved.ProjectOverlay(project).Rejected; (len(rejected) == 0) != complete {
					t.Errorf("%+v: project file rejects %+v, want complete = %v", rule, rejected, complete)
				}
			}
		}
	}
}
