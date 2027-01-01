package forbiddencalls

import (
	"go/types"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// heldViewSteps run while the writes of a worker's view wait. Calls through an interface are not followed,
// so what the steps reach that way is listed too. An adapter's own hold is not: before it, one may start
// a helper that flushes files.
var heldViewSteps = []string{
	"(*github.com/lycaon/lycaon/internal/layeredfs.Core).BeginCheckpointBarrier",
	"(*github.com/lycaon/lycaon/internal/layeredfs.Core).CheckpointBarrierValid",
	"(*github.com/lycaon/lycaon/internal/layeredfs.Core).EndCheckpointBarrier",
	"(*github.com/lycaon/lycaon/internal/layeredfs.Core).SyncGitOverlayTo",
	"(*github.com/lycaon/lycaon/internal/layeredfs/checkpoint.Publisher).heldChanges",
	"(*github.com/lycaon/lycaon/internal/layeredfs/checkpoint.Publisher).captureView",
	"(*github.com/lycaon/lycaon/internal/workspace.gitHold).Hold",
}

// processDoors start programs.
var processDoors = []string{"os/exec", "github.com/lycaon/lycaon/internal/exec", "github.com/lycaon/lycaon/internal/gitexec"}

// processStarts are the starts below os/exec.
var processStarts = []string{"os.StartProcess", "syscall.ForkExec", "syscall.StartProcess"}

var heldViews = []invariants.Invariant{{
	// A view is held for a bounded time, and a project can have any number of repositories.
	Name:  "a-held-view-starts-no-process",
	Claim: "No function that a checkpoint calls by name while it holds a view starts a process.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/layeredfs/checkpoint", "GitReader"),
		invariants.Decl("internal/workspace", "gitHold"),
		invariants.Package("internal/gitexec"),
	},
	Check: func(r *invariants.Run) {
		bodies := collectNamedCalls(r, "internal")
		var open []*types.Func
		for fn := range bodies {
			if slices.Contains(heldViewSteps, fn.FullName()) {
				open = append(open, fn)
			}
		}
		if len(open) != len(heldViewSteps) {
			r.Fatalf("found %d of the %d steps that read a held view", len(open), len(heldViewSteps))
		}
		seen := map[*types.Func]bool{}
		for len(open) > 0 {
			at := open[0]
			open = open[1:]
			if seen[at] {
				continue
			}
			seen[at] = true
			for _, call := range bodies[at].calls {
				if call.fn.Pkg() == nil {
					continue
				}
				if slices.Contains(processDoors, call.fn.Pkg().Path()) || slices.Contains(processStarts, call.fn.FullName()) {
					r.ReportAt(call.pos, invariants.ID{Call: "check", Finding: "violation", Key: bodies[at].file.Site(call.pos)}, "%s runs while a view is held; start the process before or after the hold", call.fn.FullName())
				} else if _, declared := bodies[call.fn]; declared {
					open = append(open, call.fn)
				}
			}
		}
	},
}}
