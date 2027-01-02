package watchqueries

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// Leave one path free, and keep a second preview open while the first closes.
// Only that first preview's slot can then serve the next subscription.
func TestPreviewsReturnFollowedPathsWithoutASweep(t *testing.T) {
	dir := t.TempDir()
	path := func(i int) string {
		name := filepath.Join(dir, strconv.Itoa(i))
		testutil.FailErr(t, "create path", os.WriteFile(name, nil, 0o600))
		return name
	}
	followed := followedPaths{changed: func([]observedStore) {}, sets: map[string]*pathnotice.Set{}}
	defer followed.release(func(string) bool { return false })
	begin := func(id string) (context.Context, func(error)) {
		return followed.begin(t.Context(), &queryengine.Subscription{
			WatchID:  id,
			Analysis: &sqlshape.Analysis{RevisionInputs: []sqlshape.RevisionInput{{Store: namedFilesStore}}},
		})
	}

	other, closeOther := begin("")
	defer closeOther(nil)
	testutil.FailErr(t, "arm overlapping preview", recordrelations.Follow(other, path(-1)))
	first, closeFirst := begin("")
	testutil.FailErr(t, "arm first preview", recordrelations.Follow(first, path(-4)))
	held := pathnotice.New(func(string) {})
	defer held.Close()
	var free string
	for i := 0; ; i++ {
		name := path(i)
		if err := held.Arm(name); errors.Is(err, pathnotice.ErrLimit) {
			free = name
			break
		} else {
			testutil.FailErr(t, "arm unrelated paths", err)
		}
	}
	if len(followed.sets) != 0 {
		t.Fatal("preview counted as a subscription")
	}
	closeFirst(nil)
	for _, outcome := range []error{nil, errors.New("read failed")} {
		ctx, end := begin("")
		testutil.FailErr(t, "arm next preview", recordrelations.Follow(ctx, free))
		if err := held.Arm(path(-2)); !errors.Is(err, pathnotice.ErrLimit) {
			t.Fatalf("preview did not hold its own path: %v", err)
		}
		end(outcome)
	}
	ctx, end := begin("live")
	testutil.FailErr(t, "arm subscription", recordrelations.Follow(ctx, path(-3)))
	end(nil)
	if len(followed.sets) != 1 || followed.sets["live"] == nil {
		t.Fatalf("only the subscription should remain: %v", followed.sets)
	}
}
