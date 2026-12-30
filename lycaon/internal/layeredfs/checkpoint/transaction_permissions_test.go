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
				exercisePermissions(t, mode, edit, "recover twice", 0)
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
			err = tx.ApplyChanges(t.Context(), map[string]string{"primary": root}, changes, nil)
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
	if action == "recover twice" {
		cfg.Reached = func(step TransactionStep, path string) error {
			if step == StepPermissionsChanged {
				panic(errSimulatedCrash)
			}
			return nil
		}
		crashDuring(t, func() { _, err := RecoverTransaction(t.Context(), cfg); testutil.FailErr(t, "start recovery", err) })
	}
	if action == "restart" || action == "recover twice" {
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

func TestRestrictedLandingDivergence(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		t.Run(fmt.Sprint(interrupt), func(t *testing.T) {
			root := seedProject(t, map[string]string{"earlier": "old", "item": "original"})
			dir := filepath.Join(t.TempDir(), "tx")
			txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "diverged"})
			testutil.FailErr(t, "begin", err)
			ch := writeChange("item", "landed")
			ch.Mode = 0
			testutil.FailErr(t, "land", txn.ApplyChanges(t.Context(), map[string]string{"primary": root}, []PlannedChange{deleteChange("earlier"), ch}, nil))
			txn.targets.releaseRoots()
			path := filepath.Join(root, "item")
			testutil.FailErr(t, "open", os.Chmod(path, 0600))
			testutil.FailErr(t, "edit", os.WriteFile(path, []byte("personal"), 0600))
			testutil.FailErr(t, "close", os.Chmod(path, 0))
			if interrupt {
				crashDuring(t, func() {
					_, err := RecoverTransaction(t.Context(), TransactionConfig{Dir: dir, Reached: func(step TransactionStep, path string) error {
						if step == StepPermissionsChanged {
							panic(errSimulatedCrash)
						}
						return nil
					}})
					testutil.FailErr(t, "first recovery", err)
				})
			}
			if err := recoverDir(t, dir); err == nil {
				t.Fatal("recovered over changed file")
			}
			info, err := os.Stat(path)
			testutil.FailErr(t, "inspect", err)
			if info.Mode().Perm() != 0 {
				t.Fatalf("left permissions %o", info.Mode().Perm())
			}
			testutil.FailErr(t, "read back", os.Chmod(path, 0600))
			data, err := os.ReadFile(path)
			testutil.FailErr(t, "read changed file", err)
			if string(data) != "personal" {
				t.Fatalf("lost edit: %q", data)
			}
			testutil.FailErr(t, "put back", os.WriteFile(path, []byte("landed"), 0600))
			testutil.FailErr(t, "restore access", os.Chmod(path, 0))
			testutil.FailErr(t, "recover retained originals", recoverDir(t, dir))
			for name, want := range map[string]string{"earlier": "old", "item": "original"} {
				got, err := os.ReadFile(filepath.Join(root, name))
				testutil.FailErr(t, "read original", err)
				if string(got) != want {
					t.Fatalf("%s: %q", name, got)
				}
			}
		})
	}
}

func TestRestrictedLandingSecondClosureFails(t *testing.T) {
	root := seedProject(t, map[string]string{"a": "one", "b": "two", "c": "three"})
	count := 0
	txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "closing", Reached: func(step TransactionStep, path string) error {
		if step == StepPermissionsChanged {
			count++
			if count == 2 {
				return errSimulatedCrash
			}
		}
		return nil
	}})
	testutil.FailErr(t, "begin", err)
	changes := []PlannedChange{writeChange("a", "A"), writeChange("b", "B"), writeChange("c", "C")}
	for i := range changes {
		changes[i].Mode = 0
	}
	err = txn.ApplyChanges(t.Context(), map[string]string{"primary": root}, changes, nil)
	if !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("second closure: %v", err)
	}
	for name, want := range map[string]string{"a": "one", "b": "two", "c": "three"} {
		got, err := os.ReadFile(filepath.Join(root, name))
		testutil.FailErr(t, "read original", err)
		if string(got) != want {
			t.Fatalf("%s: %q", name, got)
		}
	}
}
