package settings_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathrule"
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
		"device path rule":  {holder: "device", rules: pathRule, tool: "read", denies: map[string]bool{"primary": true, "second": true}},
		"primary path rule": {holder: "primary", rules: pathRule, tool: "read", denies: map[string]bool{"primary": true, "second": true}},
		"second path rule":  {holder: "second", rules: pathRule, tool: "read", denies: map[string]bool{"second": true}},
		"primary tool rule": {holder: "primary", tool: "fetch_url", rules: "rules:\n  - {category: tool, pattern: fetch_url, effect: deny}\n",
			denies: map[string]bool{"primary": true, "second": true}},
	} {
		t.Run(name, func(t *testing.T) {
			folders := []projectroot.RootRef{{ID: "primary", Path: t.TempDir(), IsPrimary: true}, {ID: "second", Path: t.TempDir()}}
			var attached []pathrule.Folder
			for _, folder := range folders {
				attached = append(attached, pathrule.Folder{Project: folder.Path, Here: folder.Path, ID: folder.ID, Primary: folder.IsPrimary})
				overlay := filepath.Join(folder.Path, settingsoverlay.DirName())
				testutil.FailErr(t, "create overlay", os.MkdirAll(overlay, 0o755))
				if folder.ID == tc.holder {
					testutil.FailErr(t, "write rules", os.WriteFile(filepath.Join(overlay, settingsoverlay.BasenameApprovals), []byte(tc.rules), 0o600))
				}
			}
			device := filepath.Join(t.TempDir(), "approvals.yaml")
			if tc.holder == "device" {
				testutil.FailErr(t, "write device rules", os.WriteFile(device, []byte(tc.rules), 0o600))
			}
			store, err := settings.NewApprovalStoreAt(device)
			testutil.FailErr(t, "open approvals", err)
			rules := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			for _, open := range folders {
				for _, file := range folders {
					path := filepath.Join(file.Path, "secrets", "key.pem")
					result, err := rules.Evaluate(t.Context(), hitl.ProposedAction{
						Invocation: hitl.ActionInvocation{Tool: tc.tool, Files: []string{path}, EntryFiles: []string{path}, ResolvedFiles: []string{path}},
						Scope:      hitl.ActionScope{ProjectID: "project", ProjectDir: open.Path, Folders: attached, SessionID: "chat"},
					})
					testutil.FailErr(t, "evaluate", err)
					if result.Denied != tc.denies[file.ID] {
						t.Errorf("open %s, file in %s: denied = %v, want %v", open.ID, file.ID, result.Denied, tc.denies[file.ID])
					}
				}
			}
		})
	}
}

// Approval rules that cannot be read tighten the whole project, whichever of
// its folders holds them and whichever a chat opens.
func TestUnreadableApprovalRulesTightenTheProject(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approvals", err)
	for _, holder := range []int{0, 1} {
		folders := []projectroot.RootRef{{ID: "primary", Path: t.TempDir(), IsPrimary: true}, {ID: "second", Path: t.TempDir()}}
		overlay := filepath.Join(folders[holder].Path, settingsoverlay.DirName())
		testutil.FailErr(t, "create overlay", os.MkdirAll(overlay, 0o755))
		testutil.FailErr(t, "write rules", os.WriteFile(filepath.Join(overlay, settingsoverlay.BasenameApprovals), []byte("rules: ["), 0o600))
		store.SetProjectFolders(func(string) []projectroot.RootRef { return folders })
		for _, open := range folders {
			for _, ref := range []settings.ProjectRef{{ID: "project", Dir: open.Path, Folders: folders}, {ID: "project", Dir: open.Path}} {
				if got := store.EffectiveConfig(ref).Posture; got != gate.PostureStrict {
					t.Errorf("unreadable in %s, open %s, %d folders given: posture = %q, want strict", folders[holder].ID, open.ID, len(ref.Folders), got)
				}
			}
		}
	}
}
