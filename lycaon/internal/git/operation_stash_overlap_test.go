//go:build integration && unix

package git

import (
	"bufio"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// dropDuringDrop drops the entry $1 for another command while Git drops one,
// after Git has looked its own entry up. Git reads refs/stash again once it has
// locked the list. The reference is a pipe until then, so this read waits until
// the other command is done. Each read gets its own pipe, and so cannot meet what
// the last one left. A shell holds the pipe, because the Go runtime interrupts
// its threads with signals: the reader of an interrupted open finds the pipe empty.
const dropDuringDrop = `
trap '' PIPE
ref=refs/stash log=logs/refs/stash next=stash.next
read -r oid <$ref
mkfifo $next && mv $next $ref && echo ready || exit
while exec 3>$ref; do
	if [ -e $ref.lock ]; then
		sed "/^[0-9a-f]* $1 /d" $log >$next && cat $next >$log || exit
		oid=$(tail -n 1 $next | cut -d ' ' -f 2)
		echo "$oid" >$next && mv $next $ref && echo "$oid" >&3
		exit
	fi
	mkfifo $next && mv $next $ref || exit
	echo "$oid" >&3
	exec 3>&-
done
`

func startDropDuringDrop(other *exec.Cmd) error {
	ready, err := other.StdoutPipe()
	if err != nil {
		return err
	}
	if err := other.Start(); err != nil {
		return err
	}
	_, err = bufio.NewReader(ready).ReadString('\n')
	return err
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
				other := exec.CommandContext(t.Context(), "sh", "-c", dropDuringDrop, "sh", entries[tc.taken].OID)
				other.Dir = filepath.Join(dir, ".git")
				result, err := operateWithSteps(t.Context(), t, dir, OperationRequest{Kind: "stash", Action: action, Ref: "stash@{" + strconv.Itoa(own-tc.top) + "}"},
					gitStep{before: "stash drop", act: func() error { return startDropDuringDrop(other) }})
				testutil.FailErr(t, action, err)
				if info, err := os.Lstat(filepath.Join(dir, ".git", "refs", "stash")); err == nil && info.Mode()&fs.ModeNamedPipe != 0 {
					t.Fatalf("Git did not read the reference under its lock: %+v", result)
				}
				testutil.FailErr(t, "drop an entry meanwhile", other.Wait())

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
