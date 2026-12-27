//go:build linux || darwin

package checkpoint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRestrictedLanding(t *testing.T) {
	for _, mode := range []os.FileMode{0644, 0500, 0400, 0} {
		for _, edit := range []string{"add", "change", "remove"} {
			t.Run(fmt.Sprintf("%04o/%s", mode, edit), func(t *testing.T) {
				steps := exercisePermissions(t, mode, edit, "commit", 0)
				for i := 0; i <= steps; i++ {
					exercisePermissions(t, mode, edit, "restart", i)
					exercisePermissions(t, mode, edit, "rollback", i)
				}
			})
		}
	}
}

func exercisePermissions(t *testing.T, mode os.FileMode, edit, action string, stop int) int {
	t.Helper()
	root := seedProject(t, map[string]string{"earlier": "old", "parent/unchanged": "keep"})
	dir := filepath.Join(root, "parent")
	path := filepath.Join(dir, "child")
	if edit != "add" {
		testutil.FailErr(t, "seed child", os.WriteFile(path, []byte("old"), 0644))
	}
	testutil.FailErr(t, "restrict parent", os.Chmod(dir, 0500))
	defer func() { _ = os.Chmod(dir, 0700) }()
	change := writeChange("parent/child", "new")
	change.Mode = mode
	if edit == "remove" {
		change = deleteChange("parent/child")
	}
	changes := []PlannedChange{deleteChange("earlier"), {Path: inPrimary("parent"), Action: ActionMkdir, Mode: mode}, change}
	calls := 0
	cfg := TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "access", Reached: func(step TransactionStep, path string) error {
		calls++
		if stop == calls {
			if action == "restart" {
				panic(errSimulatedCrash)
			}
			return errSimulatedCrash
		}
		return nil
	}}
	apply := func() {
		tx, err := BeginTransaction(cfg)
		if err == nil {
			defer tx.targets.releaseRoots()
			err = tx.ApplyChanges(t.Context(), map[string]string{"primary": root}, changes)
		}
		if stop > 0 {
			if !errors.Is(err, errSimulatedCrash) {
				t.Fatalf("failure at %d: %v", stop, err)
			}
			return
		}
		testutil.FailErr(t, "apply", err)
		if action == "commit" {
			testutil.FailErr(t, "commit", tx.Commit())
		}
		if action == "rollback" {
			testutil.FailErr(t, "rollback", tx.Rollback(t.Context()))
		}
	}
	if action == "restart" && stop > 0 {
		crashDuring(t, apply)
	} else {
		apply()
	}
	if action == "restart" {
		testutil.FailErr(t, "recover", recoverDir(t, cfg.Dir))
	}
	if _, err := os.Stat(filepath.Join(cfg.Dir, transactionJournalName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s step %d left journal: %v", action, stop, err)
	}
	landed := action == "commit"
	checkMode := func(p string, want os.FileMode) {
		info, err := os.Stat(p)
		testutil.FailErr(t, "read mode", err)
		if info.Mode().Perm() != want {
			t.Fatalf("%s step %d %s permissions %o, want %o", action, stop, p, info.Mode().Perm(), want)
		}
	}
	if landed {
		checkMode(dir, mode)
	} else {
		checkMode(dir, 0500)
	}
	testutil.FailErr(t, "inspect folder", os.Chmod(dir, 0700))
	check := func(p, want string) {
		body, err := os.ReadFile(p)
		if want == "" && errors.Is(err, os.ErrNotExist) {
			return
		}
		if err != nil || string(body) != want || want == "" {
			t.Fatalf("%s step %d %s: %q %v, want %q", action, stop, p, body, err, want)
		}
	}
	check(filepath.Join(dir, "unchanged"), "keep")
	if landed {
		check(filepath.Join(root, "earlier"), "")
		if edit == "remove" {
			check(path, "")
		} else {
			checkMode(path, mode)
			testutil.FailErr(t, "inspect file", os.Chmod(path, 0600))
			check(path, "new")
		}
	} else {
		check(filepath.Join(root, "earlier"), "old")
		if edit == "add" {
			check(path, "")
		} else {
			checkMode(path, 0644)
			check(path, "old")
		}
	}
	return calls
}
