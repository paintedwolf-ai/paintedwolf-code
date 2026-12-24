package settings_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Which approval rules hold follows from the folders that hold rule and file.
// The primary folder's rules of every kind hold whichever folder a chat opens.
func TestApprovalRulesHoldByFolder(t *testing.T) {
	const pathRule = "rules:\n  - {category: path, pattern: 'secrets/**', effect: deny}\n"
	for name, tc := range map[string]struct {
		holder, rules, tool string
		denies              map[string]bool
	}{
		"primary path rule":       {holder: "primary", rules: pathRule, tool: "read", denies: map[string]bool{"primary": true, "second": true}},
		"second path rule":        {holder: "second", rules: pathRule, tool: "read", denies: map[string]bool{"second": true}},
		"second unreadable rules": {holder: "second", rules: "rules: [", tool: "read"},
		"primary tool rule": {holder: "primary", tool: "fetch_url", rules: "rules:\n  - {category: tool, pattern: fetch_url, effect: deny}\n",
			denies: map[string]bool{"primary": true, "second": true}},
	} {
		t.Run(name, func(t *testing.T) {
			folders := []projectroot.RootRef{{ID: "primary", Path: t.TempDir(), IsPrimary: true}, {ID: "second", Path: t.TempDir()}}
			for _, folder := range folders {
				overlay := filepath.Join(folder.Path, settingsoverlay.DirName())
				testutil.FailErr(t, "create overlay", os.MkdirAll(overlay, 0o755))
				if folder.ID == tc.holder {
					testutil.FailErr(t, "write rules", os.WriteFile(filepath.Join(overlay, settingsoverlay.BasenameApprovals), []byte(tc.rules), 0o600))
				}
			}
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "open approvals", err)
			gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			for _, open := range folders {
				for _, file := range folders {
					path := filepath.Join(file.Path, "secrets", "key.pem")
					result, err := gate.Evaluate(t.Context(), hitl.ProposedAction{
						Invocation: hitl.ActionInvocation{Tool: tc.tool, Files: []string{path}, ResolvedFiles: []string{path},
							Places: []projectroot.FilePlaces{{Own: []projectroot.Place{{Root: file, Rel: "secrets/key.pem", Abs: filepath.ToSlash(path)}}}}},
						Scope: hitl.ActionScope{ProjectID: "project", ProjectDir: open.Path, Folders: folders, SessionID: "chat"},
					})
					testutil.FailErr(t, "evaluate", err)
					if result.Denied != tc.denies[file.ID] {
						t.Errorf("open %s, file in %s: denied = %v, want %v", open.ID, file.ID, result.Denied, tc.denies[file.ID])
					}
					if tc.denies == nil && file.ID == tc.holder && !result.Required() {
						t.Errorf("open %s, file in %s: nothing asked although its folder's rules cannot be read", open.ID, file.ID)
					}
				}
			}
		})
	}
}
