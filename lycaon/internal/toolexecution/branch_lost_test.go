package toolexecution

import (
	"context"
	"errors"
	"io/fs"
	"testing"

	"github.com/lycaon/lycaon/internal/tools"
)

var errDriveAway = errors.New("drive away")

type leavingBranch struct{ away bool }

func (b *leavingBranch) ValidateMeta(context.Context) error {
	if b.away {
		return errDriveAway
	}
	return nil
}

func (*leavingBranch) EnsureParents(context.Context, string) error { return nil }

// A drive that leaves during a call decides the call's outcome: neither "no such file" nor an empty
// success is about the worker's files.
func TestAToolReportsABranchThatLeftWhileItRan(t *testing.T) {
	branch := &leavingBranch{}
	e := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
	tc := tools.ToolContext{Source: tools.InvocationSource{WorkerBranchRoot: "/drive/job", BranchWorkspace: branch}}

	if err := e.branchLostDuringCall(t.Context(), "command", tc, fs.ErrNotExist); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing file in a branch that is there = %v", err)
	}
	branch.away = true
	for _, runErr := range []error{nil, fs.ErrNotExist} {
		if err := e.branchLostDuringCall(t.Context(), "command", tc, runErr); !errors.Is(err, errDriveAway) || errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("outcome %v with the drive away = %v", runErr, err)
		}
	}
}
