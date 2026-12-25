//go:build integration && unix

package git

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// overlapStashDrop drops the oldest entry for another command while Git drops
// one, after Git has looked its own entry up. Git reads refs/stash again once it
// has locked the list. The reference is a pipe until then, so this read waits
// until the other command is done.
func overlapStashDrop(dir string, done chan<- error) error {
	ref, next := filepath.Join(dir, ".git", "refs", "stash"), filepath.Join(dir, ".git", "stash.next")
	log := filepath.Join(dir, ".git", "logs", "refs", "stash")
	oid, err := os.ReadFile(ref)
	if err != nil {
		return err
	}
	// Each read gets its own pipe, and so cannot meet what the last one left.
	pipe := func() error {
		if err := syscall.Mkfifo(next, 0o600); err != nil {
			return err
		}
		return os.Rename(next, ref)
	}
	serve := func() (locked bool, err error) {
		reader, err := os.OpenFile(ref, os.O_WRONLY, 0)
		if err != nil {
			return false, err
		}
		defer func() { err = errors.Join(err, reader.Close()) }()
		_, lockErr := os.Lstat(ref + ".lock")
		if locked = lockErr == nil; locked {
			entries, readErr := os.ReadFile(log)
			_, newer, _ := bytes.Cut(entries, []byte("\n"))
			err = errors.Join(readErr, os.WriteFile(log, newer, 0o600), os.WriteFile(next, oid, 0o600), os.Rename(next, ref))
		} else {
			err = pipe()
		}
		if err != nil {
			return locked, err
		}
		if _, err := reader.Write(oid); err != nil && !errors.Is(err, syscall.EPIPE) {
			return locked, err
		}
		return locked, nil
	}
	if err := pipe(); err != nil {
		return err
	}
	go func() {
		for {
			if locked, err := serve(); locked || err != nil {
				done <- err
				return
			}
		}
	}()
	return nil
}

// Git names the entry it looked up and removes a position. If an older entry
// goes in between, it removes a newer one, or none, and still names ours.
func TestStashOperationNamesTheEntriesThatGoDuringItsDrop(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"pop", "drop"} {
		for name, newer := range map[string][]string{"the newest entry": nil, "an entry below another": {"it's newer\n"}} {
			t.Run(action+" "+name, func(t *testing.T) {
				t.Parallel()
				dir := operationFixture(t)
				stashPath(t, dir, "unrelated.txt", "older\n")
				own := stashPath(t, dir, "shared.txt", "stashed\n")
				ref := "stash@{0}"
				for _, body := range newer {
					stashPath(t, dir, "unrelated.txt", body)
					ref = "stash@{1}"
				}
				before := listStashes(t, dir)
				done := make(chan error, 1)
				result, err := operateWithSteps(t.Context(), t, dir, OperationRequest{Kind: "stash", Action: action, Ref: ref},
					gitStep{before: "stash drop", act: func() error { return overlapStashDrop(dir, done) }})
				testutil.FailErr(t, action, err)
				if info, err := os.Lstat(filepath.Join(dir, ".git", "refs", "stash")); err == nil && info.Mode()&fs.ModeNamedPipe != 0 {
					t.Fatalf("Git did not read the reference under its lock: %+v", result)
				}
				testutil.FailErr(t, "drop the oldest entry meanwhile", <-done)

				others := slices.DeleteFunc(slices.Clone(before), func(entry StashEntry) bool { return entry.OID == own })
				if result.Status != OperationFailed || result.Stash.Step != StashDropUnknown || result.Stash.PutBack != "" || !slices.Equal(stashObjects(result.Stash.Lost), stashObjects(others)) {
					t.Fatalf("result = %s %+v, want lost %+v: %s", result.Status, result.Stash, others, result.Diagnostics)
				}
				if left := stashObjects(listStashes(t, dir)); !slices.Equal(left, []string{own}) {
					t.Fatalf("entries = %v, want only %s", left, own)
				}
				bringBack(t, dir, result.Stash)
				listed := listStashes(t, dir)
				for _, entry := range before {
					if !slices.ContainsFunc(listed, func(e StashEntry) bool { return e.OID == entry.OID && e.Subject == entry.Subject }) {
						t.Fatalf("%+v is not listed again: %+v", entry, listed)
					}
				}
				if action == "pop" {
					requireFile(t, dir, "shared.txt", "stashed\n")
				}
			})
		}
	}
}
