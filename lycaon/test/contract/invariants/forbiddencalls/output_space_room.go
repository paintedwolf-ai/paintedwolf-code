package forbiddencalls

import "github.com/lycaon/lycaon/test/contract/invariants"

const toolOutputDir = "internal/tooloutput"

var outputSpaceRoom = []invariants.Invariant{{
	Name:  "output-space-ahead-grows-through-room",
	Claim: "Growing streams reserve ahead through Room. A sort run can reserve its known size directly.",
	Anchors: []invariants.Anchor{
		invariants.Func(toolOutputDir, "NewSpillRoom"),
		invariants.Func(toolOutputDir, "newKeptRoom"),
		invariants.Func(toolOutputDir, "Room.Grow"),
		invariants.Func("internal/tools/native/textutil", "ExternalSort.newRun"),
	},
	Check: checkOutputSpaceRoom,
}}

func checkOutputSpaceRoom(r *invariants.Run) {
	const pkg = internalPath + "tooloutput"
	for _, rule := range []struct {
		hold, method, owner string
	}{
		{"SpillHold", "ReserveSpill", "NewSpillRoom"},
		{"SpillHold", "ReserveFreeSpill", "NewSpillRoom"},
		{"KeptHold", "ReserveKept", "newKeptRoom"},
		{"KeptHold", "ReserveFreeKept", "newKeptRoom"},
	} {
		target := invariants.Identity{Pkg: pkg, Recv: rule.hold, Name: rule.method}
		var seen int
		for _, f := range r.GoFiles(invariants.Production, ".") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				fn := f.EnclosingFunc(ref.Pos)
				if fn != nil {
					owner := invariants.FuncName(fn)
					if f.Dir == toolOutputDir && owner == rule.owner {
						seen++
						return
					}
					if rule.method == "ReserveSpill" && f.Dir == "internal/tools/native/textutil" && owner == "ExternalSort.newRun" {
						return
					}
				}
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "%s must grow through tooloutput.%s", ref.Object, rule.owner)
			}, target)
		}
		r.Expect(seen, rule.method+" in "+rule.owner)
	}
}
