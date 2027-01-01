package sourcesnapshot

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A file that changes during every attempt to read it has no confirmed content,
// whatever the watcher proves and whichever survey meets the change. The capture
// says so, no earlier snapshot counts as current, and both recover once it rests.
func TestAFileThatNeverHoldsStillIsNeverExact(t *testing.T) {
	for _, status := range []repochange.SettleStatus{repochange.SettleQuiet, repochange.SettleUnproven, repochange.SettleUnsettled, repochange.SettleUnwatched} {
		for _, verify := range []Verify{VerifyStat, VerifyContent, VerifyContentOnLag} {
			for _, fromSurvey := range []int{1, 2} {
				if status == repochange.SettleQuiet && fromSurvey > 1 {
					continue // Proven delivery needs no second survey.
				}
				t.Run(fmt.Sprintf("status %v %s from survey %d", status, verify, fromSurvey), func(t *testing.T) {
					store := openSnapshotStore(t)
					root := t.TempDir()
					controlWatcher(store, func(string) repochange.SettleStatus { return status })
					content := "one line\n"
					grow := func() {
						content += "one more line\n"
						writeSource(t, root, "log.txt", content)
						notifyChange(root, "log.txt")
					}
					writeSource(t, root, "log.txt", content)
					req := Request{Roots: []Root{{Path: root}}, Verify: verify}
					rested, err := store.Ensure(t.Context(), req)
					testutil.FailErr(t, "capture the file at rest", err)

					if fromSurvey > 1 {
						promiseNothing(store)
					}
					surveys, attempts := 0, 0
					moves := status == repochange.SettleQuiet
					if moves {
						grow()
					}
					store.onSurvey = func(string) {
						if surveys++; surveys == fromSurvey && !moves {
							moves = true
							grow()
						}
					}
					store.onCapture = func(string) {
						if moves {
							attempts++
							grow()
						}
					}
					moving, err := store.Ensure(t.Context(), req)
					testutil.FailErr(t, "capture the moving file", err)
					if attempts < maxFileCaptureAttempts {
						t.Fatalf("the file moved during %d attempts, want at least %d", attempts, maxFileCaptureAttempts)
					}
					if moving.Quality == CaptureExact {
						t.Fatal("a file that never held still was captured as exact")
					}
					current, err := store.IsCurrent(t.Context(), rested.ID)
					testutil.FailErr(t, "compare the earlier snapshot", err)
					if current {
						t.Fatal("an earlier snapshot counts as current while the file moves")
					}

					store.onSurvey, store.onCapture = nil, nil
					notifyChange(root, "log.txt")
					settled, err := store.Ensure(t.Context(), req)
					testutil.FailErr(t, "capture the file at rest again", err)
					if status != repochange.SettleUnsettled && settled.Quality != CaptureExact {
						t.Fatalf("quality at rest = %q", settled.Quality)
					}
					if got, want := snapshotContentHashes(t, store, settled), diskContentHashes(t, root); got["log.txt"] != want["log.txt"] {
						t.Fatalf("content at rest = %v, want %v", got, want)
					}
				})
			}
		}
	}
}
