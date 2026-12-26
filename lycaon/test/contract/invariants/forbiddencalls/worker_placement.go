package forbiddencalls

import (
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const placementDir = "internal/workerplacement"

var workerPlacement = []invariants.Invariant{{
	Name:  "worker-placement-ownership",
	Claim: "Only the owners of worker placement may change its registry, open its folders or remove their contents.",
	Anchors: []invariants.Anchor{
		invariants.Func(placementDir, "reserve"),
		invariants.Func(placementDir, "forget"),
		invariants.Func(placementDir, "Purge"),
	},
	Check: checkPlacementOwnership,
}}

type placementCall struct {
	target invariants.Identity
	owners []string
}

func checkPlacementOwnership(r *invariants.Run) {
	const pkg = "github.com/lycaon/lycaon/" + placementDir
	checkPlacementCalls(r, placementDir, []placementCall{
		{invariants.Identity{Pkg: pkg, Name: "mutate"}, []string{"reserve", "forget", "Purge"}},
		{invariants.Identity{Pkg: pkg, Name: "save"}, []string{"reserve", "forget", "Registry.dropFolder"}},
		{invariants.Identity{Pkg: pkg, Name: "forget"}, []string{"Decision.Rollback", "ForgetBranch"}},
		{invariants.Identity{Pkg: pkg, Recv: "Registry", Name: "dropFolder"}, []string{"reserve", "forget", "Purge"}},
		{invariants.Identity{Pkg: pkg, Name: "removeUnusedFolder"}, []string{"forget"}},
		{invariants.Identity{Pkg: "os", Name: "RemoveAll"}, nil},
		{invariants.Identity{Pkg: "os", Name: "Remove"}, []string{"save"}},
		{invariants.Identity{Pkg: "os", Recv: "Root", Name: "Remove"}, []string{"removeUnusedFolder", "removeFirstWrite", "purgeContents"}},
		{invariants.Identity{Pkg: "os", Recv: "Root", Name: "RemoveAll"}, []string{"purgeContents"}},
		{invariants.Identity{Pkg: pkg, Name: "removeEmptyFolder"}, []string{"removeUnusedFolder", "removeFirstWrite", "purgeContents"}},
		{invariants.Identity{Pkg: pkg, Name: "removeFirstWrite"}, []string{"Folder.initialize"}},
		{invariants.Identity{Pkg: "os", Name: "OpenRoot"}, []string{"openPrivateFolder"}},
		{invariants.Identity{Pkg: pkg, Name: "openPrivateFolder"}, []string{"OpenFolder", "readMarker", "Folder.initialize", "removeFirstWrite"}},
		{invariants.Identity{Pkg: pkg, Name: "markerIn"}, []string{"OpenFolder", "readMarker", "Folder.initialize"}},
		{invariants.Identity{Pkg: pkg, Name: "purgeContents"}, []string{"Purge"}},
		{invariants.Identity{Pkg: "syscall", Name: "Rmdir"}, []string{"removeEmptyFolder"}},
	})
	checkPlacementCalls(r, "internal/workspace", []placementCall{
		{invariants.Identity{Pkg: "os", Name: "RemoveAll"}, []string{"forgetPlacedBranch", "CopyTreeExact"}},
		{invariants.Identity{Pkg: "os", Name: "OpenRoot"}, []string{
			"visitBranchBases", "openBranchProject", "RefuseMountedBranch", "CopyTreeExact", "TreeSHA256", "PlanTreeExact", "FlushTree", "OverlaySurveyReadDir",
		}},
		{invariants.Identity{Pkg: "os", Recv: "Root", Name: "RemoveAll"}, []string{
			"Manager.createBranchSkeleton", "Manager.RebuildWorkerWorkspace", "Manager.settleEvictedMaterializedView",
			"Manager.reopenMaterializedBranch", "removeEvictedTree", "reconcileOrphanMetaCandidate", "removeJobSandboxTreeAndMeta",
		}},
		{invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/filelock", Name: "Open"}, nil},
	})
}

func checkPlacementCalls(r *invariants.Run, dir string, rules []placementCall) {
	for _, rule := range rules {
		var seen int
		for _, f := range r.GoFiles(invariants.Production, dir) {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				fn := f.EnclosingFunc(ref.Pos)
				if fn == nil || !slices.Contains(rule.owners, invariants.FuncName(fn)) {
					r.ReportAt(ref.Pos, f.Site(ref.Pos), "%s must be reached through %v", ref.Object, rule.owners)
					return
				}
				seen++
			}, rule.target)
		}
		if len(rule.owners) != 0 {
			r.Expect(seen, "worker placement ownership of "+rule.target.Name)
		}
	}
}
