package forbiddencalls

import (
	"go/ast"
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
		type body struct {
			file *invariants.GoFile
			decl *ast.FuncDecl
			info *types.Info
		}
		bodies := map[*types.Func]body{}
		var open []*types.Func
		for _, pkg := range r.TypedPackages("internal") {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				for _, decl := range syntax[i].Decls {
					fn, ok := decl.(*ast.FuncDecl)
					if !ok || fn.Body == nil {
						continue
					}
					if declared, ok := pkg.Info.Defs[fn.Name].(*types.Func); ok {
						bodies[declared] = body{f, fn, pkg.Info}
						if slices.Contains(heldViewSteps, declared.FullName()) {
							open = append(open, declared)
						}
					}
				}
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
			from := bodies[at]
			ast.Inspect(from.decl.Body, func(n ast.Node) bool {
				ident, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				used, ok := from.info.Uses[ident].(*types.Func)
				if !ok || used.Pkg() == nil {
					return true
				}
				used = used.Origin()
				if slices.Contains(processDoors, used.Pkg().Path()) || slices.Contains(processStarts, used.FullName()) {
					r.ReportAt(ident.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: from.file.Site(ident.Pos())}, "%s runs while a view is held; start the process before or after the hold", used.FullName())
				} else if _, declared := bodies[used]; declared {
					open = append(open, used)
				}
				return true
			})
		}
	},
}}
