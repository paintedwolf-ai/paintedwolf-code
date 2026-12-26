package forbiddencalls

import (
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const placementDir = "internal/workerplacement"

var workerPlacement = []invariants.Invariant{{
	Name:  "worker-placement-ownership",
	Claim: "Folder reservations and releases hold the registry lock. Only an explicit purge may recursively remove a placement folder.",
	Anchors: []invariants.Anchor{
		invariants.Func(placementDir, "reserve"),
		invariants.Func(placementDir, "forget"),
		invariants.Func(placementDir, "Purge"),
	},
	Check: checkPlacementOwnership,
}}

func checkPlacementOwnership(r *invariants.Run) {
	const pkg = "github.com/lycaon/lycaon/" + placementDir
	for _, rule := range []struct {
		target invariants.Identity
		owners []string
	}{
		{invariants.Identity{Pkg: pkg, Name: "mutate"}, []string{"reserve", "forget", "Purge"}},
		{invariants.Identity{Pkg: pkg, Name: "save"}, []string{"reserve", "forget", "Registry.dropFolder"}},
		{invariants.Identity{Pkg: pkg, Name: "forget"}, []string{"Decision.Rollback", "ForgetBranch"}},
		{invariants.Identity{Pkg: pkg, Recv: "Registry", Name: "dropFolder"}, []string{"forget", "Purge"}},
		{invariants.Identity{Pkg: pkg, Name: "removeUnusedFolder"}, []string{"forget"}},
		{invariants.Identity{Pkg: "os", Name: "RemoveAll"}, []string{"Purge"}},
		{invariants.Identity{Pkg: "os", Name: "Remove"}, []string{"removeUnusedFolder", "save"}},
	} {
		var seen int
		for _, f := range r.GoFiles(invariants.Production, placementDir) {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				fn := f.EnclosingFunc(ref.Pos)
				if fn == nil || !slices.Contains(rule.owners, invariants.FuncName(fn)) {
					r.ReportAt(ref.Pos, "%s must be reached through %v", ref.Object, rule.owners)
					return
				}
				seen++
			}, rule.target)
		}
		r.Expect(seen, "worker placement ownership of "+rule.target.Name)
	}
}
