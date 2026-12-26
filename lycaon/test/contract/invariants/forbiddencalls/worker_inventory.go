package forbiddencalls

import (
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var workerInventory = []invariants.Invariant{{
	Name:  "worker-startup-does-not-measure",
	Claim: "Listing worker branches and recovering worker views at startup must not measure worker folders; only retention sweep, Settings inventory, and local data inventory call MeasureJobTrees.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/workspace", "ListJobTrees"),
		invariants.Func("internal/workspace", "MeasureJobTrees"),
		invariants.Func("internal/workspace", "BuildLocalDataInventory"),
		invariants.Func("internal/branchretention", "Sweep"),
		invariants.Func("internal/branchretention", "Inventory"),
	},
	Check: checkWorkerInventoryMeasuring,
}}

func checkWorkerInventoryMeasuring(r *invariants.Run) {
	const workspacePkg = internalPath + "workspace"
	measureTrees := invariants.Identity{Pkg: workspacePkg, Name: "MeasureJobTrees"}
	allowedMeasureCallers := []string{
		"BuildLocalDataInventory",
		"Sweep",
		"Inventory",
	}
	var seenPublic int
	for _, f := range r.GoFiles(invariants.Production, "internal") {
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			fn := f.EnclosingFunc(ref.Pos)
			if fn == nil || !slices.Contains(allowedMeasureCallers, invariants.FuncName(fn)) {
				r.ReportAt(ref.Pos, f.Site(ref.Pos), "MeasureJobTrees must be called only by %v", allowedMeasureCallers)
				return
			}
			seenPublic++
		}, measureTrees)
	}
	r.Expect(seenPublic, "MeasureJobTrees callers in production")

	checkPlacementCalls(r, "internal/workspace", []placementCall{
		{invariants.Identity{Pkg: workspacePkg, Name: "measureJobTreesUnder"}, []string{"MeasureJobTrees"}},
		{invariants.Identity{Pkg: workspacePkg, Name: "measureProjectJobTrees"}, []string{"measureJobTreesUnder"}},
		{invariants.Identity{Pkg: workspacePkg, Name: "measureJobTree"}, []string{"measureProjectJobTrees"}},
		{invariants.Identity{Pkg: workspacePkg, Name: "measureDirAllocatedBytes"}, []string{"measureJobTree"}},
	})
}
