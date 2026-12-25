//go:build integration && unix

package git

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// overlapStashDrop drops the entry taken for another command while Git drops one,
// after Git has looked its own entry up. Git reads refs/stash again once it
// has locked the list. The reference is a pipe until then, so this read waits
// until the other command is done.
func overlapStashDrop(dir, taken string, done chan<- error) error {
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
			entries, err := os.ReadFile(log)
			if err != nil {
				return true, err
			}
			// The second field of a line is the object of its entry.
			left := slices.DeleteFunc(bytes.SplitAfter(entries, []byte("\n")), func(line []byte) bool {
				fields := bytes.Fields(line)
				return len(fields) < 2 || string(fields[1]) == taken
			})
			oid = append(bytes.Fields(left[len(left)-1])[1], '\n')
			if err := errors.Join(os.WriteFile(log, bytes.Join(left, nil), 0o600), os.WriteFile(next, oid, 0o600), os.Rename(next, ref)); err != nil {
				return true, err
			}
		} else if err := pipe(); err != nil {
			return false, err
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

// Git names the entry it looked up and removes a position. If an entry of the
// list goes in between, that position holds another entry, or none.
func TestStashOperationNamesTheEntriesThatGoDuringItsDrop(t *testing.T) {
	t.Parallel()
	const newer, own, older = 0, 1, 2
	cases := map[string]struct {
		// top is the newest entry on the list, taken the one that another command drops.
		top, taken int
		lost       []int
		left       []int
		step       StashStep
		status     OperationStatus
	}{
		"an older entry goes, and Git takes the newer one": {top: newer, taken: older, lost: []int{newer, older}, left: []int{own}, step: StashDropUnknown, status: OperationFailed},
		"an older entry goes, and Git takes none":          {top: own, taken: older, lost: []int{older}, left: []int{own}, step: StashDropUnknown, status: OperationFailed},
		"ours goes, and Git takes the newer one":           {top: newer, taken: own, lost: []int{newer}, left: []int{older}, step: StashDropped, status: OperationFailed},
		"ours goes, and Git takes none":                    {top: own, taken: own, left: []int{older}, step: StashDropped, status: OperationCompleted},
	}
	for _, action := range []string{"pop", "drop"} {
		for name, tc := range cases {
			t.Run(action+"/"+name, func(t *testing.T) {
				t.Parallel()
				dir := operationFixture(t)
				entries := make([]StashEntry, 3)
				stash := func(entry int, path, body string) {
					stashPath(t, dir, path, body)
					entries[entry] = listStashes(t, dir)[0]
				}
				stash(older, "unrelated.txt", "older\n")
				stash(own, "shared.txt", "stashed\n")
				if tc.top == newer {
					stash(newer, "unrelated.txt", "it's newer\n")
				}
				objects := func(which []int) []string {
					oids := []string{}
					for _, entry := range which {
						oids = append(oids, entries[entry].OID)
					}
					return oids
				}
				done := make(chan error, 1)
				result, err := operateWithSteps(t.Context(), t, dir, OperationRequest{Kind: "stash", Action: action, Ref: "stash@{" + strconv.Itoa(own-tc.top) + "}"},
					gitStep{before: "stash drop", act: func() error { return overlapStashDrop(dir, entries[tc.taken].OID, done) }})
				testutil.FailErr(t, action, err)
				if info, err := os.Lstat(filepath.Join(dir, ".git", "refs", "stash")); err == nil && info.Mode()&fs.ModeNamedPipe != 0 {
					t.Fatalf("Git did not read the reference under its lock: %+v", result)
				}
				testutil.FailErr(t, "drop an entry meanwhile", <-done)

				if result.Status != tc.status || result.Stash.Step != tc.step || result.Stash.PutBack != "" || !slices.Equal(stashObjects(result.Stash.Lost), objects(tc.lost)) {
					t.Fatalf("result = %s %+v, want %s %q, lost %v: %s", result.Status, result.Stash, tc.status, tc.step, objects(tc.lost), result.Diagnostics)
				}
				if left := stashObjects(listStashes(t, dir)); !slices.Equal(left, objects(tc.left)) {
					t.Fatalf("entries = %v, want %v", left, objects(tc.left))
				}
				bringBack(t, dir, result.Stash)
				listed := listStashes(t, dir)
				for _, lost := range tc.lost {
					if !slices.ContainsFunc(listed, func(entry StashEntry) bool {
						return entry.OID == entries[lost].OID && entry.Subject == entries[lost].Subject
					}) {
						t.Fatalf("%+v is not listed again: %+v", entries[lost], listed)
					}
				}
				if action == "pop" {
					requireFile(t, dir, "shared.txt", "stashed\n")
				}
			})
		}
	}
}
