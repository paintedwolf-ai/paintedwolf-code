package settings_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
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
		"device path rule":  {holder: "device", rules: pathRule, tool: "read", denies: map[string]bool{"primary": true, "second": true}},
		"primary path rule": {holder: "primary", rules: pathRule, tool: "read", denies: map[string]bool{"primary": true, "second": true}},
		"second path rule":  {holder: "second", rules: pathRule, tool: "read", denies: map[string]bool{"second": true}},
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
						Invocation: hitl.ActionInvocation{Tool: tc.tool, Files: []string{path}, ResolvedFiles: []string{path},
							Places: []projectroot.FilePlaces{{Own: []projectroot.Place{{Root: file, Rel: "secrets/key.pem", Abs: filepath.ToSlash(path)}}}}},
						Scope: hitl.ActionScope{ProjectID: "project", ProjectDir: open.Path, Folders: folders, SessionID: "chat"},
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

// Outside every folder a bare name holds at any depth of the path, and a
// pattern that reads from a folder holds for nothing.
func TestPathRuleOutsideEveryFolder(t *testing.T) {
	folder := projectroot.RootRef{ID: "primary", Path: t.TempDir(), IsPrimary: true}
	for _, tc := range []struct {
		pattern, path string
		folder, want  bool
	}{
		{"secrets", "/outside/secrets", false, true},
		{"secrets", "/outside/secrets/below/key", false, true},
		{"secrets", "/outside/secrets", true, true},
		{"secrets", "/outside/other", true, false},
		{"./*", "/outside", true, false},
		{"./**", "/outside", true, false},
		{"./**", "/outside/file", false, false},
		{"**", "/outside", true, true},
		{"/outside/**", "/outside", true, true},
	} {
		rule := settings.PathRuleEverywhere(tc.pattern, []projectroot.RootRef{folder})
		for _, rel := range []string{"", tc.path} {
			if got := rule.Covers(projectroot.Place{Rel: rel, Abs: tc.path, Folder: tc.folder}); got != tc.want {
				t.Errorf("%s covers %s (folder %v, rel %q) = %v, want %v", tc.pattern, tc.path, tc.folder, rel, got, tc.want)
			}
		}
	}
}

// An operation on a folder reaches every file in it, so the folder is covered
// whenever any new file there would be.
func TestFolderIsCoveredLikeAnyFileInIt(t *testing.T) {
	root := projectroot.RootRef{ID: "primary", Label: "app", Path: t.TempDir(), IsPrimary: true}
	at := func(rel string, folder bool) projectroot.Place {
		return projectroot.Place{Root: root, Rel: rel, Abs: filepath.ToSlash(filepath.Join(root.Path, rel)), Folder: folder}
	}
	covered := 0
	for _, pattern := range []string{"secrets", "data/secrets", "data/secrets/**", "data/secrets/*", "data/**", "**/secrets/**", "@app/data/secrets/**",
		filepath.ToSlash(root.Path) + "/data/secrets/**", "*.pem", "data/secrets/*.pem", "data/secrets/key.pem", "**"} {
		rule := settings.PathRuleEverywhere(pattern, []projectroot.RootRef{root})
		for _, folder := range []string{".", "data", "data/secrets", "data/secrets/below", "other"} {
			want := rule.Covers(at(filepath.ToSlash(filepath.Join(folder, "unforeseen")), false))
			if got := rule.Covers(at(folder, true)); got != want {
				t.Errorf("%s: folder %s covered = %v, a new file in it = %v", pattern, folder, got, want)
			}
			if want {
				covered++
			}
		}
	}
	if covered == 0 {
		t.Fatal("no pattern covered any folder")
	}
}
