package forbiddencalls

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	workerPkg          = "github.com/lycaon/lycaon/internal/worker"
	workerAdmissionPkg = "github.com/lycaon/lycaon/internal/session/workeradmission"
)

// workerJobWriters create a worker's job, each through the next one.
var workerJobWriters = []invariants.Identity{
	{Pkg: workerPkg, Recv: "WorkerQueue", Name: "Enqueue"},
	{Pkg: workerPkg, Recv: "SQLQueue", Name: "Enqueue"},
	{Pkg: workerPkg, Recv: "SQLQueue", Name: "EnqueueWithProjectID"},
	{Pkg: workerPkg, Recv: "SQLStore", Name: "InsertTask"},
	{Pkg: workerPkg, Name: "insertTask"},
	{Pkg: "github.com/lycaon/lycaon/internal/db", Recv: "Queries", Name: "InsertWorkerJob"},
}

var coordinationChecks = []invariants.Identity{
	{Pkg: workerAdmissionPkg, Recv: "CoordinationRecordsGate", Name: "CheckStart"},
	{Pkg: workerAdmissionPkg, Recv: "CoordinationRecordsGate", Name: "CheckInstruct"},
}

// workerStarts maps each function that starts a round of a worker to the one
// that asks the coordination gate for it.
var workerStarts = map[string]string{
	"internal/worker.RegisterTaskTool":             "internal/worker.RegisterTaskTool",
	"internal/worker.roundEnqueuer":                "internal/workerops.Service.instruct",
	"internal/worker.SQLStore.settleWorkerRoundTx": "internal/app/workerruntime.Runtime.coordinationRefusal",
	"internal/workertopology.Runtime.DispatchUnit": "internal/workertopology.Runtime.DispatchUnit",
}

// workerFixtureDirs seed stores and start no worker.
var workerFixtureDirs = []string{"internal/harnessfixture", "internal/api/contractfixture"}

var workerStartDoors = []invariants.Invariant{{
	// A worker that starts lends its coordinator the right to read coordination
	// records, so every start asks whether the rules allow that.
	Name: "worker-starts-ask-the-coordination-gate",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/worker", "insertTask"),
		invariants.Decl("internal/session/workeradmission", "CoordinationRecordsGate.CheckStart"),
		invariants.Decl("internal/session/workeradmission", "CoordinationRecordsGate.CheckInstruct"),
	},
	Check: func(r *invariants.Run) {
		writers := map[string]bool{}
		for _, w := range workerJobWriters {
			writers[strings.TrimPrefix(w.Pkg, "github.com/lycaon/lycaon/")+"."+strings.TrimPrefix(w.Recv+"."+w.Name, ".")] = true
		}
		asking := map[string]bool{}
		starting := map[string]string{}
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd") {
			if slices.ContainsFunc(workerFixtureDirs, func(dir string) bool { return f.Dir == dir || strings.HasPrefix(f.Dir, dir+"/") }) {
				continue
			}
			site := func(ref invariants.Reference) string {
				if fn := f.EnclosingFunc(ref.Pos); fn != nil {
					return f.Dir + "." + invariants.FuncName(fn)
				}
				return f.Dir
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) { asking[site(ref)] = true }, coordinationChecks...)
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if from := site(ref); !writers[from] {
					starting[from] = f.Site(ref.Pos)
				}
			}, workerJobWriters...)
		}
		for from, at := range starting {
			gate, known := workerStarts[from]
			switch {
			case !known:
				r.Report("%s starts a worker: ask CoordinationRecordsGate first and name the function that asks in workerStarts", at)
			case !asking[gate]:
				r.Report("%s starts a worker, but %s doesn't ask CoordinationRecordsGate", at, gate)
			}
		}
		for from := range workerStarts {
			if starting[from] == "" {
				r.Report("%s starts no worker: remove it from workerStarts", from)
			}
		}
	},
}}
