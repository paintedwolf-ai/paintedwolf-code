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

func TestLandingAllowsReplacingAndRemovingSymlinksPointingAtProtectedFiles(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, "")
	facts := rootfacts.Install(t)
	keyFile := filepath.Join(facts.Home, ".ssh", "authorized_keys")
	credFile := filepath.Join(facts.Home, ".aws", "credentials")
	stateFile := filepath.Join(facts.Home, ".config", "paintedwolf", "inside", "keep.txt")
	for p, body := range map[string]string{
		keyFile:   "ssh-ed25519 ORIG\n",
		credFile:  "[default]\nkey=orig\n",
		stateFile: "host-orig\n",
	} {
		testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(p), 0o700))
		testutil.FailErr(t, "seed target", os.WriteFile(p, []byte(body), 0o600))
	}

	proj := filepath.Join(facts.Home, "work", "repo")
	testutil.FailErr(t, "mkdir proj", os.MkdirAll(proj, 0o755))
	replaceLinks := map[string]string{
		"replace-key":   keyFile,
		"replace-cred":  credFile,
		"replace-state": stateFile,
	}
	deleteLinks := map[string]string{
		"delete-key":   keyFile,
		"delete-cred":  credFile,
		"delete-state": stateFile,
	}
	for name, dest := range replaceLinks {
		testutil.FailErr(t, "symlink replace", os.Symlink(dest, filepath.Join(proj, name)))
	}
	for name, dest := range deleteLinks {
		testutil.FailErr(t, "symlink delete", os.Symlink(dest, filepath.Join(proj, name)))
	}

	changes := []PlannedChange{
		writeChange("replace-key", "safe-key\n"),
		writeChange("replace-cred", "safe-cred\n"),
		writeChange("replace-state", "safe-state\n"),
		{Path: inPrimary("delete-key"), Action: ActionDelete},
		{Path: inPrimary("delete-cred"), Action: ActionDelete},
		{Path: inPrimary("delete-state"), Action: ActionDelete},
	}
	txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "symlink-entries"})
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "apply", txn.ApplyChanges(t.Context(), map[string]string{"primary": proj}, changes, nil))
	testutil.FailErr(t, "commit", txn.Commit())

	for name, want := range map[string]string{
		"replace-key":   "safe-key\n",
		"replace-cred":  "safe-cred\n",
		"replace-state": "safe-state\n",
	} {
		info, err := os.Lstat(filepath.Join(proj, name))
		testutil.FailErr(t, "lstat replaced", err)
		if info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("%s is still a symlink", name)
		}
		got, err := os.ReadFile(filepath.Join(proj, name))
		testutil.FailErr(t, "read replaced", err)
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	for name := range deleteLinks {
		if _, err := os.Lstat(filepath.Join(proj, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists after delete: %v", name, err)
		}
	}
	// The protected files themselves were never modified.
	for p, want := range map[string]string{
		keyFile:   "ssh-ed25519 ORIG\n",
		credFile:  "[default]\nkey=orig\n",
		stateFile: "host-orig\n",
	} {
		got, err := os.ReadFile(p)
		testutil.FailErr(t, "read protected", err)
		if string(got) != want {
			t.Fatalf("protected %s changed to %q, want %q", p, got, want)
		}
	}
}

func TestLandingExactPathApprovalOpensProtectedPathsOnly(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, "")
	facts := rootfacts.Install(t)
	keyAbs := filepath.Join(facts.Home, ".ssh", "authorized_keys")
	credAbs := filepath.Join(facts.Home, ".aws", "credentials")
	stateAbs := filepath.Join(facts.Home, ".config", "paintedwolf", "evil.txt")
	testutil.FailErr(t, "mkdir ssh", os.MkdirAll(filepath.Dir(keyAbs), 0o700))
	testutil.FailErr(t, "mkdir aws", os.MkdirAll(filepath.Dir(credAbs), 0o700))
	testutil.FailErr(t, "mkdir state", os.MkdirAll(filepath.Dir(stateAbs), 0o700))

	// Approved key-material and credential-stores paths land cleanly.
	txn, err := BeginTransaction(TransactionConfig{
		Dir:                filepath.Join(t.TempDir(), "tx-ok"),
		ID:                 "approved-protected",
		ApprovedWritePaths: []string{keyAbs, credAbs, stateAbs},
	})
	testutil.FailErr(t, "begin ok", err)
	testutil.FailErr(t, "apply ok", txn.ApplyChanges(t.Context(), map[string]string{"primary": facts.Home}, []PlannedChange{
		writeChange(".ssh/authorized_keys", "ssh-ed25519 APPROVED\n"),
		writeChange(".aws/credentials", "[default]\napproved=1\n"),
	}, nil))
	testutil.FailErr(t, "commit ok", txn.Commit())

	// Host storage stays closed even when passed in ApprovedWritePaths.
	txnBad, err := BeginTransaction(TransactionConfig{
		Dir:                filepath.Join(t.TempDir(), "tx-bad"),
		ID:                 "host-storage-still-closed",
		ApprovedWritePaths: []string{stateAbs},
	})
	testutil.FailErr(t, "begin bad", err)
	err = txnBad.ApplyChanges(t.Context(), map[string]string{"primary": facts.Home}, []PlannedChange{
		writeChange(".config/paintedwolf/evil.txt", "nope\n"),
	}, nil)
	if !errors.Is(err, layeredfs.ErrInvalidRoot) {
		t.Fatalf("host storage with approval returned %v, want ErrInvalidRoot", err)
	}
}
