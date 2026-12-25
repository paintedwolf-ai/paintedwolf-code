package git

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// forcedEnd is what the disk holds when the program ends at one step.
type forcedEnd struct{ scene, records string }

func forcedEndNow(t *testing.T, s changeScene) forcedEnd {
	t.Helper()
	end := forcedEnd{scene: filepath.Join(t.TempDir(), "scene"), records: filepath.Join(t.TempDir(), "records")}
	testutil.FailErr(t, "keep scene", os.CopyFS(end.scene, os.DirFS(s.root)))
	testutil.FailErr(t, "keep records", os.CopyFS(end.records, os.DirFS(s.mgr.lockRecords)))
	return end
}

// restore puts the disk back as it was, with the program that wrote it gone.
func (e forcedEnd) restore(t *testing.T, s changeScene) {
	t.Helper()
	for from, to := range map[string]string{e.scene: s.root, e.records: s.mgr.lockRecords} {
		testutil.FailErr(t, "clear", os.RemoveAll(to))
		testutil.FailErr(t, "restore", os.CopyFS(to, os.DirFS(from)))
	}
	records, err := filepath.Glob(filepath.Join(s.mgr.lockRecords, "*.json"))
	testutil.FailErr(t, "list records", err)
	for _, path := range records {
		raw, err := os.ReadFile(path)
		testutil.FailErr(t, "read record", err)
		var claim indexClaim
		testutil.FailErr(t, "decode record", json.Unmarshal(raw, &claim))
		if self, ok := osprocess.IncarnationOf(os.Getpid()); !ok || claim.Holder != self {
			t.Fatalf("the record names %v, want this process", claim.Holder)
		}
		claim.Holder.Start--
		raw, err = json.Marshal(claim)
		testutil.FailErr(t, "encode record", err)
		testutil.FailErr(t, "write record", os.WriteFile(path, raw, 0o600))
	}
}

// forcedEnds runs a commit and returns the disk at each of its steps, and which
// of them is the first after the branch moved.
func forcedEnds(t *testing.T, s changeScene, opts GitCommitOpts) (ends []forcedEnd, moved int) {
	t.Helper()
	head := gittest.Run(t, s.repo, "rev-parse", "HEAD")
	moved = -1
	s.mgr.did = func() {
		if moved < 0 && gittest.Run(t, s.repo, "rev-parse", "HEAD") != head {
			moved = len(ends)
		}
		ends = append(ends, forcedEndNow(t, s))
	}
	testutil.FailErr(t, "commit", commit(opts)(t.Context(), s))
	s.mgr.did = nil
	if moved < 1 {
		t.Fatalf("the branch moved at step %d of %d", moved, len(ends))
	}
	return ends, moved
}

func cutOffAfterTheCommit(t *testing.T, s changeScene) {
	t.Helper()
	dirty(t, s)
	ends, moved := forcedEnds(t, s, GitCommitOpts{Paths: []string{"kept.txt", "new.txt"}})
	ends[moved].restore(t, s)
}

// Wherever the program is ended while it commits, its next start leaves the
// repository as it was or with the whole commit, so Git never shows a staged
// change that nobody made.
func TestAForcedEndLeavesNoHalfMadeCommit(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string]GitCommitOpts{
		"everything":         {},
		"chosen files":       {Paths: []string{"kept.txt", "new.txt"}},
		"amend chosen files": {Amend: true, Paths: []string{"kept.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newChangeScene(t)
			dirty(t, s)
			before := s.state(t)
			ends, moved := forcedEnds(t, s, opts)
			completed := s.state(t)

			settled := func(what string, want string) {
				t.Helper()
				if got := s.state(t); got != want {
					t.Errorf("%s: the repository is\n%s\nwant\n%s", what, got, want)
				}
				left, err := filepath.Glob(filepath.Join(s.repo, ".git", "index.*"))
				testutil.FailErr(t, "look for leftovers", err)
				records, err := os.ReadDir(s.mgr.lockRecords)
				testutil.FailErr(t, "read records", err)
				if len(left)+len(records) != 0 {
					t.Errorf("%s: left %q and %v", what, left, records)
				}
			}
			for at, end := range ends {
				want := before
				if at >= moved {
					want = completed
				}
				end.restore(t, s)
				<-s.mgr.SettleIndexLocks(t.Context())
				settled(fmt.Sprintf("ended at step %d of %d", at+1, len(ends)), want)
			}
			// The next start can be ended by force as well.
			ends[moved].restore(t, s)
			again := settleSteps(t, s)
			for at, end := range again {
				end.restore(t, s)
				<-s.mgr.SettleIndexLocks(t.Context())
				settled(fmt.Sprintf("ended again at step %d of %d", at+1, len(again)), completed)
			}
		})
	}
}

func settleSteps(t *testing.T, s changeScene) (ends []forcedEnd) {
	t.Helper()
	records, err := filepath.Glob(filepath.Join(s.mgr.lockRecords, "*.json"))
	testutil.FailErr(t, "list records", err)
	if len(records) != 1 {
		t.Fatalf("records %q, want one", records)
	}
	raw, err := os.ReadFile(records[0])
	testutil.FailErr(t, "read record", err)
	s.mgr.did = func() {
		end := forcedEndNow(t, s)
		// restore expects the record as this process wrote it.
		copied := filepath.Join(end.records, filepath.Base(records[0]))
		if _, err := os.Stat(copied); err == nil {
			var claim indexClaim
			testutil.FailErr(t, "decode record", json.Unmarshal(raw, &claim))
			claim.Holder.Start++
			own, err := json.Marshal(claim)
			testutil.FailErr(t, "encode record", err)
			testutil.FailErr(t, "write record", os.WriteFile(copied, own, 0o600))
		}
		ends = append(ends, end)
	}
	<-s.mgr.SettleIndexLocks(t.Context())
	s.mgr.did = nil
	if len(ends) == 0 {
		t.Fatal("the next start did nothing")
	}
	return ends
}

// What a person staged after the forced end stays; every other file of the
// commit still gets its entry.
func TestWhatWasStagedAfterAForcedEndStays(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string]GitCommitOpts{
		"everything":   {},
		"chosen files": {Paths: []string{"kept.txt", "new.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newChangeScene(t)
			dirty(t, s)
			ends, moved := forcedEnds(t, s, opts)
			staged := gittest.Run(t, s.repo, "diff", "--cached", "--name-only")
			ends[moved].restore(t, s)
			testutil.FailErr(t, "remove lock by hand", os.Remove(filepath.Join(s.repo, ".git", "index.lock")))
			s.write(t, "kept.txt", "mine\n")
			gittest.Run(t, s.repo, "add", "--", "kept.txt")

			<-s.mgr.SettleIndexLocks(t.Context())
			if got := strings.TrimSpace(gittest.Run(t, s.repo, "show", ":kept.txt")); got != "mine" {
				t.Errorf("the index holds %q for the file staged since, want mine", got)
			}
			if got, want := gittest.Run(t, s.repo, "diff", "--cached", "--name-only"), "kept.txt\n"+staged; got != want {
				t.Errorf("Git shows as staged\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// A commit that somebody else made meanwhile is not taken for ours.
func TestAnotherCommitAfterAForcedEndChangesNoIndex(t *testing.T) {
	t.Parallel()
	s := newChangeScene(t)
	dirty(t, s)
	ends, moved := forcedEnds(t, s, GitCommitOpts{Paths: []string{"kept.txt"}})
	ends[moved-1].restore(t, s)
	testutil.FailErr(t, "remove lock by hand", os.Remove(filepath.Join(s.repo, ".git", "index.lock")))
	gittest.Run(t, s.repo, "commit", "-m", "Theirs")
	want := s.state(t)
	<-s.mgr.SettleIndexLocks(t.Context())
	if got := s.state(t); got != want {
		t.Errorf("the repository is\n%s\nwant\n%s", got, want)
	}
}
