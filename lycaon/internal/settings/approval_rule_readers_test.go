package settings_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The device file, a save, a project file and the settings request agree on
// which rule is complete, and none of them loses one that is not.
func TestEveryReaderAgreesOnACompleteApprovalRule(t *testing.T) {
	absRoot := filepath.Join(t.TempDir(), "out")
	values := []string{"", " ", "tool", " tool ", "write_root", " write_root ", absRoot, "ask", " ask ", "fetch_url"}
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
				projOverlay := saved.ProjectOverlay(project)
				if rejected := projOverlay.Rejected; (len(rejected) == 0) != complete {
					t.Errorf("%+v: project file rejects %+v, want complete = %v", rule, rejected, complete)
				}
				if complete && err == nil && len(projOverlay.Config.Rules) == 1 && len(loaded.OverlayRules()) == 1 {
					if projOverlay.Config.Rules[0] != loaded.OverlayRules()[0] {
						t.Errorf("%+v: project rule %+v differs from device rule %+v", rule, projOverlay.Config.Rules[0], loaded.OverlayRules()[0])
					}
				}
			}
		}
	}
}

// Saved approvals with an empty or whitespace-only id, category, pattern, or
// scope are refused by both file load (without mutating the file) and PutGlobal.
func TestIncompleteApprovalGrantsAreRefused(t *testing.T) {
	valid := settings.ApprovalGrant{
		ID:       "grant-1",
		Scope:    hitl.ApprovalGrantScopeDevice,
		Category: settings.ApprovalCategoryHost,
		Pattern:  "example.com",
		Title:    "Allow example.com",
	}
	cases := []struct {
		name   string
		mutate func(*settings.ApprovalGrant)
	}{
		{"empty id", func(g *settings.ApprovalGrant) { g.ID = "" }},
		{"whitespace id", func(g *settings.ApprovalGrant) { g.ID = "   " }},
		{"empty category", func(g *settings.ApprovalGrant) { g.Category = "" }},
		{"whitespace category", func(g *settings.ApprovalGrant) { g.Category = "   " }},
		{"empty pattern", func(g *settings.ApprovalGrant) { g.Pattern = "" }},
		{"whitespace pattern", func(g *settings.ApprovalGrant) { g.Pattern = "   " }},
		{"empty scope", func(g *settings.ApprovalGrant) { g.Scope = "" }},
		{"whitespace scope", func(g *settings.ApprovalGrant) { g.Scope = "   " }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := valid
			tc.mutate(&g)
			raw := fmt.Appendf(nil, "grants:\n  - {id: %q, scope: %q, category: %q, pattern: %q, title: %q}\n",
				g.ID, g.Scope, g.Category, g.Pattern, g.Title)
			path := filepath.Join(t.TempDir(), "approvals.yaml")
			testutil.FailErr(t, "write grants", os.WriteFile(path, raw, 0o600))
			if _, err := settings.NewApprovalStoreAt(path); err == nil {
				t.Fatalf("NewApprovalStoreAt accepted %s", tc.name)
			}
			after, err := os.ReadFile(path)
			testutil.FailErr(t, "read grants after refusal", err)
			if string(after) != string(raw) {
				t.Fatalf("NewApprovalStoreAt mutated approvals.yaml on refusal")
			}

			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "fresh.yaml"))
			testutil.FailErr(t, "open empty approvals", err)
			if err := store.PutGlobal(settings.ApprovalConfig{Grants: []settings.ApprovalGrant{g}}); err == nil {
				t.Fatalf("PutGlobal accepted %s", tc.name)
			}
		})
	}
}
