package forbiddencalls

import (
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var workerTouches = []invariants.Invariant{{
	Name:  "worker-writes-follow-commit",
	Claim: "Only committed writes enter worker history. Command and terminal launches share one observer for writable processes.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/session/workerworkspace", "TouchLedger.RecordTouch"),
		invariants.Func("internal/session/workerworkspace", "Service.AfterWorkerWrite"),
		invariants.Func("internal/tools/native", "observeCommittedWorkerWrite"),
		invariants.Func("internal/tools", "AgentCommandLaunch"),
	},
	Check: checkWorkerTouches,
}}

func checkWorkerTouches(r *invariants.Run) {
	const (
		workspace = "internal/session/workerworkspace"
		tools     = "internal/tools"
	)
	record := invariants.Identity{Pkg: internalPath + "session/workerworkspace", Recv: "TouchLedger", Name: "RecordTouch"}
	concrete := invariants.Identity{Pkg: record.Pkg, Recv: "Service", Name: "AfterWorkerWrite"}
	after := invariants.Identity{Pkg: internalPath + "tools", Recv: "WorkerWriteCoordinator", Name: "AfterWorkerWrite"}
	begin := invariants.Identity{Pkg: internalPath + "tools", Recv: "WorkerWriteCoordinator", Name: "BeginWorkerEffect"}
	launch := invariants.Identity{Pkg: internalPath + "exec", Name: "AgentLaunch"}
	allowed := map[invariants.Identity]string{
		record: workspace + ":Service.AfterWorkerWrite",
		after:  tools + "/native:observeCommittedWorkerWrite",
		begin:  tools + ":AgentCommandLaunch",
		launch: tools + ":AgentCommandLaunch",
	}
	seen := make(map[invariants.Identity]int)
	for _, f := range r.GoFiles(invariants.Production, "internal") {
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			if ref.Object == launch && !strings.HasPrefix(f.Rel, tools+"/") {
				return
			}
			fn := f.EnclosingFunc(ref.Pos)
			want := allowed[ref.Object]
			if ref.Object == begin && path.Dir(f.Rel) == tools+"/native" {
				want = tools + "/native:beginWorkerEffect"
			}
			if ref.Object == concrete {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "use the worker write coordinator at commit")
				return
			}
			if fn == nil || path.Dir(f.Rel)+":"+invariants.FuncName(fn) != want {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "%s belongs only in %s", ref.Object, want)
				return
			}
			seen[ref.Object]++
		}, record, after, begin, launch, concrete)
	}
	for _, id := range []invariants.Identity{record, after, begin, launch} {
		r.Expect(seen[id], "worker write boundary of "+id.Name)
	}
}
