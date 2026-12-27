//go:build darwin || linux

package sourcetree

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The open folders on screen show what the disk holds although the file watcher
// loses every event.
func TestShownFoldersMatchTheDiskWithoutFileEvents(t *testing.T) {
	type step struct {
		change func(root string) error
		want   []string
	}
	write := func(rel string) func(string) error {
		return func(root string) error { return os.WriteFile(filepath.Join(root, rel), nil, 0o600) }
	}
	remove := func(rel string) func(string) error {
		return func(root string) error { return os.RemoveAll(filepath.Join(root, rel)) }
	}
	for name, tc := range map[string]struct {
		// unfollowed happens after the rows were read and before they are followed.
		unfollowed func(root string) error
		steps      []step
	}{
		"already changed": {write("sub/new"), []step{
			{nil, []string{".", "sub", "sub/new", "sub/old"}},
		}},
		"entries come and go": {nil, []step{
			{write("sub/new"), []string{".", "sub", "sub/new", "sub/old"}},
			{remove("sub/old"), []string{".", "sub", "sub/new"}},
			{write("top"), []string{".", "sub", "sub/new", "top"}},
		}},
		"another folder takes the name": {nil, []step{
			{func(root string) error {
				return errors.Join(remove("sub")(root), os.Mkdir(filepath.Join(root, "sub"), 0o700), write("sub/first")(root))
			}, []string{".", "sub", "sub/first"}},
			{write("sub/second"), []string{".", "sub", "sub/first", "sub/second"}},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			view, root := viewFixture(t)
			repochangetest.ControlStream(t, root.Path, repochange.SettleUnproven)
			testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root.Path, "sub"), 0o700))
			testutil.FailErr(t, "create file", write("sub/old")(root.Path))
			for _, dir := range []string{".", "sub"} {
				testutil.FailErr(t, "open folder", view.Disclose(t.Context(), nil, IntentEntry{Address: Address{Root: root.ID, Path: dir}, Disclosure: Disclosure{Open: true}}))
			}
			shown := captureForTest(t, view)
			if tc.unfollowed != nil {
				testutil.FailErr(t, "change before following", tc.unfollowed(root.Path))
			}
			_, extent := shown.Revision()
			testutil.FailErr(t, "follow shown folders", view.Follow(t.Context(), "pane", shown, 0, extent.Rows))
			for _, step := range tc.steps {
				if step.change != nil {
					testutil.FailErr(t, "change the disk", step.change(root.Path))
				}
				var got []string
				testutil.WaitFor(t, "the tree shows the disk", func() bool {
					frame, err := frameForTest(t, view, t.Context(), FrameRequest{Limit: 100})
					testutil.FailErr(t, "read the tree", err)
					got = got[:0]
					for _, row := range frame.Rows {
						got = append(got, row.Address.Path)
					}
					return slices.Equal(got, step.want)
				})
			}
		})
	}
}

// refollow followed by a narrowed Follow drops folders that are no longer shown.
func TestRefollowThenNarrowedFollowDropsUnshownFolder(t *testing.T) {
	view, root := viewFixture(t)
	repochangetest.ControlStream(t, root.Path, repochange.SettleUnproven)
	subPath := filepath.Join(root.Path, "sub")
	testutil.FailErr(t, "create folder", os.Mkdir(subPath, 0o700))
	testutil.FailErr(t, "create file", os.WriteFile(filepath.Join(subPath, "old"), nil, 0o600))
	for _, dir := range []string{".", "sub"} {
		testutil.FailErr(t, "open folder", view.Disclose(t.Context(), nil, IntentEntry{Address: Address{Root: root.ID, Path: dir}, Disclosure: Disclosure{Open: true}}))
	}
	shown := captureForTest(t, view)
	_, extent := shown.Revision()
	testutil.FailErr(t, "follow both folders", view.Follow(t.Context(), "pane", shown, 0, extent.Rows))

	view.mu.Lock()
	view.live.dirty[Address{Root: root.ID, Path: "sub"}] = true
	view.mu.Unlock()
	view.refollow()

	// Narrow to row 0 ("."), leaving "sub" unshown.
	testutil.FailErr(t, "narrow follow to root", view.Follow(t.Context(), "pane", shown, 0, 1))

	view.live.following.Lock()
	pane := view.live.panes["pane"]
	res := pane.set.Follow([]string{root.Path, subPath})
	view.live.following.Unlock()
	if len(res.Missed) != 0 {
		t.Fatalf("re-follow unshown folder missed: %v", res.Missed)
	}
	if !slices.Contains(res.Added, subPath) {
		t.Fatal("unshown folder remained followed after refollow and narrowed Follow")
	}
}

// Swapping 200 folders for 200 others while other sets hold 312 paths follows
// and relists all new folders, and folders truly over the limit are read once.
func TestFollowNearLimitSwapsFoldersAndReadsOverflowOnce(t *testing.T) {
	holderDir := t.TempDir()
	holderPaths := make([]string, 0, 312)
	for i := range 312 {
		dir := filepath.Join(holderDir, fmt.Sprintf("h-%03d", i))
		testutil.FailErr(t, "mkdir holder", os.Mkdir(dir, 0o700))
		holderPaths = append(holderPaths, dir)
	}
	holder := pathnotice.New(func(string) {})
	t.Cleanup(holder.Close)
	if res := holder.Follow(holderPaths); len(res.Missed) != 0 {
		t.Fatalf("holder follow missed: %v", res.Missed)
	}

	view, root := viewFixture(t)
	repochangetest.ControlStream(t, root.Path, repochange.SettleUnproven)
	testutil.FailErr(t, "open root", view.Disclose(t.Context(), nil, IntentEntry{Address: Address{Root: root.ID, Path: "."}, Disclosure: Disclosure{Open: true}}))
	for i := range 199 {
		name := fmt.Sprintf("a-%03d", i)
		testutil.FailErr(t, "mkdir a", os.Mkdir(filepath.Join(root.Path, name), 0o700))
		testutil.FailErr(t, "open a", view.Disclose(t.Context(), nil, IntentEntry{Address: Address{Root: root.ID, Path: name}, Disclosure: Disclosure{Open: true}}))
	}
	for i := range 199 {
		name := fmt.Sprintf("b-%03d", i)
		testutil.FailErr(t, "mkdir b", os.Mkdir(filepath.Join(root.Path, name), 0o700))
		testutil.FailErr(t, "open b", view.Disclose(t.Context(), nil, IntentEntry{Address: Address{Root: root.ID, Path: name}, Disclosure: Disclosure{Open: true}}))
	}
	shown := captureForTest(t, view)

	// Rows 0..199: "." plus a-000..a-198 (200 folders); 312 + 200 = 512.
	testutil.FailErr(t, "follow group A", view.Follow(t.Context(), "pane", shown, 0, 200))

	// Write a file in b-198 after capture and swap the pane to group B
	// ("." ancestor plus b-000..b-198 = 200 folders).
	testutil.FailErr(t, "write before swap", os.WriteFile(filepath.Join(root.Path, "b-198", "before"), nil, 0o600))
	testutil.FailErr(t, "follow group B", view.Follow(t.Context(), "pane", shown, 200, 399))

	hasRow := func(want string) bool {
		p := captureForTest(t, view)
		_, ext := p.Revision()
		for offset := int64(0); offset < ext.Rows; {
			frame, err := p.Frame(t.Context(), FrameRequest{Offset: offset, Limit: int(min(ext.Rows-offset, pagedview.MaxRows))})
			testutil.FailErr(t, "read tree", err)
			for _, row := range frame.Rows {
				if row.Address.Path == want {
					return true
				}
			}
			if len(frame.Rows) == 0 {
				break
			}
			offset += int64(len(frame.Rows))
		}
		return false
	}
	testutil.WaitFor(t, "new group B folder is relisted after swap", func() bool { return hasRow("b-198/before") })

	// A later disk change in b-198 arrives because b-198 is followed.
	testutil.FailErr(t, "write after swap", os.WriteFile(filepath.Join(root.Path, "b-198", "after"), nil, 0o600))
	testutil.WaitFor(t, "later change in swapped folder arrives", func() bool { return hasRow("b-198/after") })

	// Truly over the limit: fill 511 slots in holder so only "." fits and c-over overflows.
	for i := 312; i < 511; i++ {
		dir := filepath.Join(holderDir, fmt.Sprintf("h-%03d", i))
		testutil.FailErr(t, "mkdir extra holder", os.Mkdir(dir, 0o700))
		holderPaths = append(holderPaths, dir)
	}
	testutil.FailErr(t, "unfollow pane before refill", func() error { view.Unfollow("pane"); return nil }())
	if res := holder.Follow(holderPaths); len(res.Missed) != 0 {
		t.Fatalf("refill holder missed: %v", res.Missed)
	}
	overDir := filepath.Join(root.Path, "c-over")
	testutil.FailErr(t, "mkdir c-over", os.Mkdir(overDir, 0o700))
	testutil.FailErr(t, "open c-over", view.Disclose(t.Context(), nil, IntentEntry{Address: Address{Root: root.ID, Path: "c-over"}, Disclosure: Disclosure{Open: true}}))
	shownOver := captureForTest(t, view)
	testutil.FailErr(t, "write in overflow folder", os.WriteFile(filepath.Join(overDir, "once"), nil, 0o600))
	_, extentOver := shownOver.Revision()
	testutil.FailErr(t, "follow over limit", view.Follow(t.Context(), "pane", shownOver, extentOver.Rows-1, extentOver.Rows))
	testutil.WaitFor(t, "overflow folder is read once", func() bool { return hasRow("c-over/once") })
}
