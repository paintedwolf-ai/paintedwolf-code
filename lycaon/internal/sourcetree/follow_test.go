//go:build darwin || linux

package sourcetree

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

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
	added, err := pane.set.Arm(subPath)
	view.live.following.Unlock()
	testutil.FailErr(t, "re-arm unshown folder", err)
	if !added {
		t.Fatal("unshown folder remained followed after refollow and narrowed Follow")
	}
}
