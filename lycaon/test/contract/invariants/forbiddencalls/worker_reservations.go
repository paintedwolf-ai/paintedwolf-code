package forbiddencalls

import (
	"go/ast"
	"path"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// The rule reads one function at a time: it does not see whether the review
// covers the same file, or a change made without the native change records.
var workerReservations = []invariants.Invariant{{
	Name:  "native-changes-reserve-in-their-review",
	Claim: "ReviewFileChanges alone reserves a worker's files, and every native change is reviewed in the function that makes it.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/tools", "ToolContext.ReviewFileChanges"),
		invariants.Func("internal/tools", "ToolContext.reserveWorkerFiles"),
		invariants.Func("internal/tools/native", "reviewAgentMutation"),
		invariants.Func("internal/tools/native", "prepareAgentMutation"),
		invariants.Func("internal/tools/native", "discardAgentEntry"),
	},
	Check: checkWorkerReservations,
}}

func checkWorkerReservations(r *invariants.Run) {
	const tools, native = "internal/tools", "internal/tools/native"
	before := invariants.Identity{Pkg: internalPath + "tools", Recv: "WorkerWriteCoordinator", Name: "BeforeWorkerWrite"}
	concrete := invariants.Identity{Pkg: internalPath + "session/workerworkspace", Recv: "Service", Name: "BeforeWorkerWrite"}
	reserve := invariants.Identity{Pkg: internalPath + "tools", Recv: "ToolContext", Name: "reserveWorkerFiles"}
	review := invariants.Identity{Pkg: internalPath + "tools/native", Name: "reviewAgentMutation"}
	reviewHeld := invariants.Identity{Pkg: internalPath + "tools/native", Name: "reviewHeldAgentMutation"}
	prepare := invariants.Identity{Pkg: internalPath + "tools/native", Name: "prepareAgentMutation"}
	discard := invariants.Identity{Pkg: internalPath + "tools/native", Name: "discardAgentEntry"}
	callers := map[invariants.Identity]string{
		before:  tools + ":ToolContext.reserveWorkerFiles",
		reserve: tools + ":ToolContext.ReviewFileChanges",
	}
	seen := map[invariants.Identity]int{}
	for _, f := range r.GoFiles(invariants.Production, "internal") {
		reviews := map[*ast.FuncDecl]bool{}
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			reviews[f.EnclosingFunc(ref.Pos)] = true
		}, review, reviewHeld)
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			seen[ref.Object]++
			fn, name := f.EnclosingFunc(ref.Pos), ""
			if fn != nil {
				name = path.Dir(f.Rel) + ":" + invariants.FuncName(fn)
			}
			id := invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}
			switch ref.Object {
			case before, reserve, concrete:
				if want := callers[ref.Object]; name == "" || name != want {
					r.ReportAt(ref.Pos, id, "reserve a worker's files through ToolContext.ReviewFileChanges")
				}
			case prepare, discard:
				// discardAgentEntry makes the removal that its caller reviewed.
				if name != native+":discardAgentEntry" && !reviews[fn] {
					r.ReportAt(ref.Pos, id, "review this change with reviewAgentMutation before making it")
				}
			}
		}, before, concrete, reserve, prepare, discard)
	}
	for _, id := range []invariants.Identity{before, reserve, prepare, discard} {
		r.Expect(seen[id], "native change boundary of "+id.Name)
	}
}
