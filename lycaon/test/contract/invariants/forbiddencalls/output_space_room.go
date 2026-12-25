package forbiddencalls

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	toolOutputDir = "internal/tooloutput"
	toolOutputPkg = "github.com/lycaon/lycaon/internal/tooloutput"
	textutilDir   = "internal/tools/native/textutil"
)

var outputSpaceRoom = []invariants.Invariant{{
	// One place outside outputspace (tooloutput.Room.Grow) decides how much
	// room is reserved ahead of present bytes. Growing working files use
	// tooloutput.NewSpillRoom; only sorter.newRun (whose run size is already
	// known) calls ReserveSpill directly.
	Name: "output-space-ahead-grows-through-room",
	Anchors: []invariants.Anchor{
		invariants.Func(toolOutputDir, "NewSpillRoom"),
		invariants.Func(toolOutputDir, "Room.Grow"),
	},
	Check: checkOutputSpaceRoom,
}}

func checkOutputSpaceRoom(r *invariants.Run) {
	freeRefs := 0
	spillRefs := 0
	freeTargets := []invariants.Identity{
		{Pkg: toolOutputPkg, Recv: "SpillAdmission", Name: "ReserveFreeSpill"},
		{Pkg: toolOutputPkg, Recv: "KeptAdmission", Name: "ReserveFreeKept"},
	}
	spillTarget := invariants.Identity{Pkg: toolOutputPkg, Recv: "SpillAdmission", Name: "ReserveSpill"}

	for _, f := range r.GoFiles(invariants.Production, ".") {
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			if f.Dir == toolOutputDir {
				freeRefs++
				return
			}
			r.ReportAt(ref.Pos, "only internal/tooloutput (Room.Grow) may decide ahead-of-read free-room reservations")
		}, freeTargets...)

		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			fn := f.EnclosingFunc(ref.Pos)
			if f.Dir == toolOutputDir && fn != nil && invariants.FuncName(fn) == "NewSpillRoom" {
				spillRefs++
				return
			}
			if f.Dir == textutilDir && fn != nil && invariants.FuncName(fn) == "sorter.newRun" {
				spillRefs++
				return
			}
			r.ReportAt(ref.Pos, "working files must grow through tooloutput.NewSpillRoom rather than calling SpillAdmission.ReserveSpill directly (e.g. with spill_bytes)")
		}, spillTarget)
	}
	r.Expect(freeRefs, "free-room admission references inside internal/tooloutput")
	r.Expect(spillRefs, "SpillAdmission.ReserveSpill references inside permitted boundaries")
}
