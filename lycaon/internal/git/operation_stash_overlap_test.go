//go:build integration && unix

package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
func overlapStashDrop(ctx context.Context, dir, taken string) (func() error, error) {
	ref, next := filepath.Join(dir, ".git", "refs", "stash"), filepath.Join(dir, ".git", "stash.next")
	log := filepath.Join(dir, ".git", "logs", "refs", "stash")
	oid, err := os.ReadFile(ref)
	if err != nil {
		return nil, err
	}
	// Each read gets its own pipe, and so cannot meet what the last one left.
	pipe := func() error {
		if err := syscall.Mkfifo(next, 0o600); err != nil {
			return err
		}
		return os.Rename(next, ref)
	}
	serve := func(writer *os.File) (locked bool, err error) {
		defer func() { err = errors.Join(err, writer.Close()) }()
		_, lockErr := os.Lstat(ref + ".lock")
		if lockErr != nil && !errors.Is(lockErr, os.ErrNotExist) {
			return false, lockErr
		}
		if locked = lockErr == nil; locked {
			if err := changeStashList(log, taken, next, ref); err != nil {
				return true, err
			}
			oid, err = os.ReadFile(ref)
			if err != nil {
				return true, err
			}
		} else if err := pipe(); err != nil {
			return false, err
		}
		if _, err := writer.Write(oid); err != nil {
			return locked, err
		}
		return locked, nil
	}
	if err := pipe(); err != nil {
		return nil, err
	}
	return func() error {
		for reads := 0; ; {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("Git stopped before locking the stash after %d reads: %w", reads, err)
			}
			// A blocking open cannot observe that Git has stopped reading.
			writer, err := os.OpenFile(ref, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if errors.Is(err, syscall.ENXIO) {
				runtime.Gosched()
				continue
			}
			if err != nil {
				return err
			}
			reads++
			if locked, err := serve(writer); locked || err != nil {
				return err
			}
		}
	}, nil
}

func changeStashList(log, taken, next, ref string) error {
	var oid []byte
	entries, err := os.ReadFile(log)
	if err != nil {
		return err
	}
	// The second field of a line is the object of its entry.
	var left []byte
	removed := 0
	for _, line := range bytes.SplitAfter(entries, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		fields := bytes.Fields(line)
		if len(fields) < 2 {
			return errors.New("malformed stash log")
		}
		if string(fields[1]) == taken {
			removed++
			continue
		}
		left = append(left, line...)
		oid = []byte(string(fields[1]) + "\n")
	}
	if removed != 1 || len(left) == 0 {
		return fmt.Errorf("removed %d entries, left %d log bytes", removed, len(left))
	}
	if err := os.WriteFile(log, left, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(next, oid, 0o600); err != nil {
		return err
	}
	if err := os.Rename(next, ref); err != nil {
		return err
	}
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
		"an older entry goes, and Git takes the newer one": {top: newer, taken: older, lost: []int{newer, older}, left: []int{own}, step: StashStillListed, status: OperationFailed},
		"an older entry goes, and Git takes none":          {top: own, taken: older, lost: []int{older}, left: []int{own}, step: StashStillListed, status: OperationFailed},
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
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var done chan error
				start := func() error {
					serve, err := overlapStashDrop(ctx, dir, entries[tc.taken].OID)
					if err != nil {
						return err
					}
					done = make(chan error, 1)
					go func() {
						err := serve()
						if err != nil {
							cancel()
						}
						done <- err
					}()
					return nil
				}
				result, err := operateWithSteps(ctx, t, dir, OperationRequest{Kind: "stash", Action: action, Ref: "stash@{" + strconv.Itoa(own-tc.top) + "}"},
					gitStep{before: "stash drop", act: start})
				cancel()
				if done != nil {
					err = errors.Join(err, <-done)
				}
				testutil.FailErr(t, action, err)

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
