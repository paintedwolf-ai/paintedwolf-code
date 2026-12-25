package sourceledger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Whatever the retention budget holds and however a command changes a file, its
// result names exactly the files history cannot put back.
func TestAResultNamesExactlyTheChangesThatCannotBeUndone(t *testing.T) {
	files := []string{"deleted.txt", "moved.txt", "rewritten.txt", "untouched.txt"}
	partial := false
	for budget := 0; budget <= 2*len(files); budget++ {
		ledger := openDiskLedger(t)
		store, ctx, root := ledger.store, context.Background(), ledger.root
		insertChat(t, store, ctx, "s1", "")
		outside := outsideDir(t)
		outsideID := outsideRoot(t, store, ctx)
		for _, dir := range []string{root, outside} {
			for _, name := range files {
				writeRootFile(t, dir, name, "before "+dir+name+"\n")
			}
		}
		store.Commands.retention.files = budget
		window := openOutsideWindow(t, store, ctx, root, outside)
		for _, dir := range []string{root, outside} {
			testutil.FailErr(t, "delete a file", os.Remove(filepath.Join(dir, "deleted.txt")))
			testutil.FailErr(t, "move a file", os.Rename(filepath.Join(dir, "moved.txt"), filepath.Join(dir, "elsewhere.txt")))
			writeRootFile(t, dir, "rewritten.txt", "after\n")
		}
		deliverWrites(ctx, root, "deleted.txt", "moved.txt", "elsewhere.txt", "rewritten.txt")
		closeAndSettle(t, ctx, window)

		var want []string
		for _, file := range sessionWalk(t, store, ctx).Files {
			for _, effect := range file.Effects {
				compared, err := store.Comparisons.CompareEffect(ctx, "p1", effect.ID)
				testutil.FailErr(t, "compare a change", err)
				if effect.BeforeVersionID == "" {
					if effect.BeforeContentNotKept {
						t.Fatalf("budget %d: a file that began here has lost content: %+v", budget, effect)
					}
					continue
				}
				_, err = store.History.ReadRestorableVersion(ctx, "p1", effect.BeforeVersionID)
				if lost := errors.Is(err, ErrVersionUnavailable); effect.BeforeContentNotKept != lost {
					t.Fatalf("budget %d: lost content is %v, the change says %v: %+v", budget, lost, effect.BeforeContentNotKept, effect)
				}
				if compared.Before.SHA256 == compared.After.SHA256 {
					continue
				}
				if errors.Is(err, ErrVersionUnavailable) {
					path := filepath.Join(root, effect.Path)
					if effect.RootID == outsideID {
						path = projectroot.OutsideAbs(effect.Path)
					}
					want = append(want, path)
					continue
				}
				testutil.FailErr(t, "restore a change", err)
			}
		}
		var got []string
		got = append(got, window.UnkeptContent().Paths...)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("budget %d: the result names %v, history cannot restore %v", budget, got, want)
		}
		if budget == 0 && len(got) == 0 {
			t.Fatal("nothing was kept and the result names no file")
		}
		partial = partial || (budget > 0 && len(got) > 0)
	}
	if !partial {
		t.Fatal("no budget kept some files and not others")
	}
}

// A finding reaches the agent exactly once: in the result when the comparison
// ended before it, and as a late report when the result was published first.
func TestAFindingReachesTheAgentInItsResultOrLate(t *testing.T) {
	for _, publishedFirst := range []bool{false, true} {
		for _, lost := range []bool{false, true} {
			ledger := openDiskLedger(t)
			store, ctx, root := ledger.store, context.Background(), ledger.root
			writeRootFile(t, root, "a.txt", "before\n")
			var late []LateObservation
			store.Commands.SetLateObservation(func(_ context.Context, found LateObservation) { late = append(late, found) })
			if lost {
				store.Commands.retention.files = 0
			}
			window := openTestWindow(t, store, ctx, root, "make")
			if publishedFirst && window.PrepareReceipt() {
				t.Fatal("a running command's comparison counts as finished")
			}
			writeRootFile(t, root, "a.txt", "after\n")
			deliverWrites(ctx, root, "a.txt")
			testutil.FailErr(t, "settle", store.Commands.settleCommandWindow(ctx, window.window, time.Now()))

			if !publishedFirst && !window.PrepareReceipt() {
				t.Fatal("a finished comparison counts as open")
			}
			inResult := !publishedFirst && len(window.UnkeptContent().Paths) > 0
			reported := len(late) == 1 && len(late[0].Unkept.Paths) == 1 && late[0].CommandLine == "make"
			if len(late) > 1 || inResult != (lost && !publishedFirst) || reported != (lost && publishedFirst) {
				t.Fatalf("published first %v, lost %v: in the result %v, late %+v", publishedFirst, lost, inResult, late)
			}
		}
	}
}
