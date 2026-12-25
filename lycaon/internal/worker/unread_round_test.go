package worker

import (
	"fmt"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
)

// Whether a folder is a worker's lane is unknown while its round cannot be read, so it stays.
func TestAFolderStaysWhileItsRoundCannotBeRead(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	unread := testdbfixture.Open(t, "unread.db")
	testutil.FailErr(t, "close the records", unread.Close())
	records := workerrecords.New(unread)
	f.queue.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(f.manager, records), Records: records, State: workerlane.NewM14State(f.queue)})

	won, err := f.queue.Fail(t.Context(), task, os.ErrDeadlineExceeded)
	if err != nil || !won {
		t.Fatalf("fail: won=%v err=%v", won, err)
	}
	if !treePresent(t, task.WorkspaceRoot) {
		t.Fatal("the folder was removed")
	}
}

// A round that ends because its folder could not be read leaves the folder where it is.
func TestAFolderThatCannotBeReadStaysWhenItsRoundEnds(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)

	won, err := f.queue.Fail(t.Context(), task, fmt.Errorf("%w: %w", ErrWorkerBranchUnread, os.ErrPermission))
	if err != nil || !won {
		t.Fatalf("fail: won=%v err=%v", won, err)
	}
	if !treePresent(t, task.WorkspaceRoot) {
		t.Fatal("the folder was removed")
	}
}

// treePresent reads whether a branch's tree is there.
func treePresent(t *testing.T, root string) bool {
	t.Helper()
	present, err := workspace.BranchTreePresent(root)
	testutil.FailErr(t, "look for the tree", err)
	return present
}
