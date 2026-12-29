package forbiddencalls

import (
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var workerInventory = []invariants.Invariant{{
	Name:  "worker-startup-does-not-measure",
	Claim: "Listing worker branches and recovering worker views at startup must not measure worker folders; only retention sweep and Settings inventory call MeasureJobTree.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/workspace", "ListJobTrees"),
		invariants.Func("internal/workspace", "MeasureJobTree"),
		invariants.Func("internal/branchretention", "Sweep"),
		invariants.Func("internal/branchretention", "Inventory"),
	},
	Check: checkWorkerInventoryMeasuring,
}}

func checkWorkerInventoryMeasuring(r *invariants.Run) {
	const workspacePkg = internalPath + "workspace"
	const retentionPkg = internalPath + "branchretention"
	measureTree := invariants.Identity{Pkg: workspacePkg, Name: "MeasureJobTree"}
	allowedMeasureCallers := []string{
		"Sweep",
		"Inventory",
	}
	var seenPublic int
	for _, f := range r.GoFiles(invariants.Production, "internal") {
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			fn := f.EnclosingFunc(ref.Pos)
			if f.Pkg != retentionPkg || fn == nil || !slices.Contains(allowedMeasureCallers, invariants.FuncName(fn)) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "MeasureJobTree must be called only by %s.%v", retentionPkg, allowedMeasureCallers)
				return
			}
			seenPublic++
		}, measureTree)
	}
	r.Expect(seenPublic, "MeasureJobTree callers in production")

	checkPlacementCalls(r, "internal/workspace", []placementCall{
		{invariants.Identity{Pkg: workspacePkg, Name: "measureJobTree"}, []string{"MeasureJobTree"}},
		{invariants.Identity{Pkg: workspacePkg, Name: "measureDirAllocatedBytes"}, []string{"measureJobTree"}},
	})
}
