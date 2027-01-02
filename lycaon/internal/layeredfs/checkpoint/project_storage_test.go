//go:build darwin || linux

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
)

func TestLandingChecksEveryResolvedTargetBeforeWriting(t *testing.T) {
	for _, name := range []string{"project", "child", "alias", "wider", "linked parent", "draft", "ordinary"} {
		t.Run(name, func(t *testing.T) {
			wide := t.TempDir()
			state := filepath.Join(wide, "host")
			t.Setenv(configdir.EnvConfigDir, state)
			project := filepath.Join(state, "projects", "p")
			dir := filepath.Join(project, "tool-output")
			testutil.FailErr(t, "make host folder", os.MkdirAll(dir, 0700))
			testutil.FailErr(t, "link host folder", os.Symlink("host/projects/p", filepath.Join(wide, "alias")))
			root, rel := wide, "tool-output/x"
			switch name {
			case "project":
				root = project
			case "child":
				root, rel = dir, "x"
			case "alias":
				root = filepath.Join(wide, "alias")
			case "linked parent":
				rel = "alias/tool-output/x"
			case "wider":
				rel = "host/projects/p/tool-output/x"
			case "draft":
				root = enginepaths.DraftWorkspaceUnder(state, "p")
			}
			testutil.FailErr(t, "prepare output", os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0700))
			txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "publish"})
			testutil.FailErr(t, "begin", err)
			err = txn.ApplyChanges(t.Context(), map[string]string{"primary": root}, []PlannedChange{writeChange("a", "a"), writeChange(rel, "x")}, nil)
			if name == "ordinary" || name == "draft" {
				testutil.FailErr(t, "land", err)
				testutil.FailErr(t, "commit", txn.Commit())
				for path, want := range map[string]string{"a": "a", rel: "x"} {
					got, err := os.ReadFile(filepath.Join(root, path))
					if err != nil || string(got) != want {
						t.Fatalf("landed %s: %q %v", path, got, err)
					}
				}
				return
			}
			if !errors.Is(err, layeredfs.ErrInvalidRoot) {
				t.Fatalf("landing into host data returned %v", err)
			}
			for _, path := range []string{"a", rel} {
				if _, err := os.Lstat(filepath.Join(root, path)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s not absent: %v", path, err)
				}
			}
		})
	}
}

func TestLandingAroundHostStorage(t *testing.T) {
	for _, action := range []PlannedActionKind{ActionMkdir, ActionDelete, ActionReplaceWithDirectory} {
		t.Run(string(action), func(t *testing.T) {
			root := t.TempDir()
			folder := filepath.Join(root, "outer")
			state := filepath.Join(folder, "host")
			t.Setenv(configdir.EnvConfigDir, state)
			testutil.FailErr(t, "prepare storage", os.MkdirAll(state, 0700))
			txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "publish"})
			testutil.FailErr(t, "begin", err)
			err = txn.ApplyChanges(t.Context(), map[string]string{"primary": root}, []PlannedChange{{Path: inPrimary("outer"), Action: action, Mode: 0750}}, nil)
			if action == ActionMkdir {
				testutil.FailErr(t, "change mode", err)
				testutil.FailErr(t, "commit", txn.Commit())
				info, err := os.Stat(folder)
				testutil.FailErr(t, "read mode", err)
				if info.Mode().Perm() != 0750 {
					t.Fatalf("mode = %v", info.Mode())
				}
			} else if !errors.Is(err, layeredfs.ErrInvalidRoot) {
				t.Fatalf("removing storage returned %v", err)
			}
			_, err = os.Stat(state)
			testutil.FailErr(t, "storage survives", err)
		})
	}
}

func TestLandingRefusesMkdirInsideHostStorage(t *testing.T) {
	wide := t.TempDir()
	state := filepath.Join(wide, "host")
	t.Setenv(configdir.EnvConfigDir, state)
	testutil.FailErr(t, "prepare storage", os.MkdirAll(state, 0o700))

	txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "mkdir-state"})
	testutil.FailErr(t, "begin", err)
	err = txn.ApplyChanges(t.Context(), map[string]string{"primary": wide}, []PlannedChange{
		writeChange("ok.txt", "ok"),
		{Path: inPrimary("host/newdir"), Action: ActionMkdir, Mode: 0o700},
	}, nil)
	if !errors.Is(err, layeredfs.ErrInvalidRoot) {
		t.Fatalf("mkdir inside host storage returned %v, want ErrInvalidRoot", err)
	}
	for _, rel := range []string{"ok.txt", "host/newdir"} {
		if _, statErr := os.Lstat(filepath.Join(wide, rel)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s not absent after refusal: %v", rel, statErr)
		}
	}
}

func TestLandingRefusesProtectedCredentialAndKeyPathsInAttachedHome(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(t *testing.T, facts rootfacts.Facts)
		change PlannedChange
	}{
		{
			name:   "key material file",
			change: writeChange(".ssh/authorized_keys", "ssh-ed25519 AAAA"),
		},
		{
			name:   "key material mkdir",
			change: PlannedChange{Path: inPrimary(".ssh/newdir"), Action: ActionMkdir, Mode: 0o700},
		},
		{
			name:   "credential store file",
			change: writeChange(".aws/credentials", "[default]\n"),
		},
		{
			name: "credential store rewrite sibling",
			setup: func(t *testing.T, facts rootfacts.Facts) {
				prev := confine.SetCredentialStorePathsSource(func() []string { return []string{"~/.aws/credentials"} })
				t.Cleanup(func() { confine.SetCredentialStorePathsSource(prev) })
			},
			change: writeChange(".aws/.tmp-credentials123", "[default]\n"),
		},
		{
			name: "delete folder containing credential store",
			setup: func(t *testing.T, facts rootfacts.Facts) {
				prev := confine.SetCredentialStorePathsSource(func() []string { return []string{"~/.config/gh/hosts.yml"} })
				t.Cleanup(func() { confine.SetCredentialStorePathsSource(prev) })
				gh := filepath.Join(facts.Home, ".config", "gh")
				testutil.FailErr(t, "mkdir gh", os.MkdirAll(gh, 0o700))
				testutil.FailErr(t, "seed hosts", os.WriteFile(filepath.Join(gh, "hosts.yml"), []byte("github.com:\n"), 0o600))
			},
			change: PlannedChange{Path: inPrimary(".config/gh"), Action: ActionDelete},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(configdir.EnvConfigDir, "")
			facts := rootfacts.Install(t)
			if tc.setup != nil {
				tc.setup(t, facts)
			}
			txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "protected-home"})
			testutil.FailErr(t, "begin", err)
			err = txn.ApplyChanges(t.Context(), map[string]string{"primary": facts.Home}, []PlannedChange{
				writeChange("work/repo/ok.txt", "ok"),
				tc.change,
			}, nil)
			if !errors.Is(err, layeredfs.ErrInvalidRoot) {
				t.Fatalf("landing %s returned %v, want ErrInvalidRoot", tc.name, err)
			}
			if _, statErr := os.Lstat(filepath.Join(facts.Home, "work/repo/ok.txt")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("ok.txt not absent after refusal: %v", statErr)
			}
		})
	}
}
