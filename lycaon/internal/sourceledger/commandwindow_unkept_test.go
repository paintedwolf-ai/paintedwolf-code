package sourceledger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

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
				if effect.BeforeVersionID == "" || compared.Before.SHA256 == compared.After.SHA256 {
					continue
				}
				_, err = store.History.ReadRestorableVersion(ctx, "p1", effect.BeforeVersionID)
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
		if fact := window.UnkeptContent(); fact != nil {
			got = append(got, fact.Paths...)
		}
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
