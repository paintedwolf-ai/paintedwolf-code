package forbiddencalls

import (
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// workerJobStartExceptions names non-test fixture packages that seed synthetic
// worker jobs directly for UI harnesses and API contract fixtures.
var workerJobStartExceptions = map[string]string{
	internalPath + "harnessfixture":      "UI harness seeds synthetic overlay jobs",
	internalPath + "api/contractfixture": "API contract fixture seeds synthetic source-root jobs",
	internalPath + "testdbseed":          "test database seeder",
	internalPath + "testdbfixture":       "test database fixture",
}

var workerJobStart = []invariants.Invariant{{
	Name:  "worker-jobs-start-through-one-door",
	Claim: "Production code inserts a worker job and starts its round only through workerrecords.Store.StartWorkerRound inside SQLQueue.EnqueueWithTx so no worker job exists without its round.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/workerrecords", "Store.StartWorkerRound"),
		invariants.Func("internal/workerrecords", "Store.AdmitRound"),
		invariants.Func("internal/workerrecords", "Store.StartRound"),
		invariants.Func("internal/worker", "SQLQueue.EnqueueWithTx"),
		invariants.Func("internal/worker", "insertTask"),
	},
	Check: checkWorkerJobStart,
}}

func checkWorkerJobStart(r *invariants.Run) {
	const (
		dbPkg       = internalPath + "db"
		recordsPkg  = internalPath + "workerrecords"
		workerPkg   = internalPath + "worker"
		topologyPkg = internalPath + "workertopology"
	)

	// 1. Raw SQLite job inserts stay inside worker.insertTask, and insertTask stays
	// inside SQLStore.InsertTask and SQLQueue.EnqueueWithTx.
	checkWorkerStartRefs(r, invariants.Identity{Pkg: dbPkg, Recv: "Queries", Name: "InsertWorkerJob"}, map[string][]string{
		workerPkg: {"insertTask"},
	})
	checkWorkerStartRefs(r, invariants.Identity{Pkg: workerPkg, Name: "insertTask"}, map[string][]string{
		workerPkg: {"SQLStore.InsertTask", "SQLQueue.EnqueueWithTx"},
	})

	// 2. Direct store inserts stay inside SQLQueue.EnqueueWithProjectID (used by fixtures/tests).
	checkWorkerStartRefs(r, invariants.Identity{Pkg: workerPkg, Recv: "SQLStore", Name: "InsertTask"}, map[string][]string{
		workerPkg: {"SQLQueue.EnqueueWithProjectID"},
	})

	// 3. Non-transactional Enqueue methods are not called by production starts.
	checkWorkerStartRefs(r, invariants.Identity{Pkg: workerPkg, Recv: "WorkerQueue", Name: "Enqueue"}, nil)
	checkWorkerStartRefs(r, invariants.Identity{Pkg: workerPkg, Recv: "SQLQueue", Name: "Enqueue"}, nil)
	checkWorkerStartRefs(r, invariants.Identity{Pkg: workerPkg, Recv: "SQLQueue", Name: "EnqueueWithProjectID"}, map[string][]string{
		workerPkg: {"SQLQueue.Enqueue"},
	})

	// 4. Separate round-admission methods are fixture-only; production starts go through StartWorkerRound.
	checkWorkerStartRefs(r, invariants.Identity{Pkg: recordsPkg, Recv: "Store", Name: "AdmitRound"}, nil)
	checkWorkerStartRefs(r, invariants.Identity{Pkg: recordsPkg, Recv: "Store", Name: "StartRound"}, nil)

	// 5. Transactional EnqueueWithTx is reached only by the three production starts
	// (task, instruct_worker, and topology dispatch) and SQLQueue.EnqueueWithProjectID.
	allowedTxCallers := map[string][]string{
		workerPkg:   {"SQLQueue.EnqueueWithProjectID", "startAtomicTask", "roundEnqueuer"},
		topologyPkg: {"Runtime.DispatchUnit"},
	}
	checkWorkerStartRefs(r, invariants.Identity{Pkg: workerPkg, Recv: "WorkerQueue", Name: "EnqueueWithTx"}, allowedTxCallers)
	checkWorkerStartRefs(r, invariants.Identity{Pkg: workerPkg, Recv: "SQLQueue", Name: "EnqueueWithTx"}, allowedTxCallers)
}

func checkWorkerStartRefs(r *invariants.Run, target invariants.Identity, allowed map[string][]string) {
	var seen int
	for _, f := range r.GoFiles(invariants.Production, "internal", "cmd") {
		if _, exempt := workerJobStartExceptions[f.Pkg]; exempt {
			continue
		}
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			fn := f.EnclosingFunc(ref.Pos)
			if fn != nil && slices.Contains(allowed[f.Pkg], invariants.FuncName(fn)) {
				seen++
				return
			}
			r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "worker job insert %s must go through workerrecords.Store.StartWorkerRound inside EnqueueWithTx", ref.Object)
		}, target)
	}
	if len(allowed) > 0 {
		r.Expect(seen, "worker job start door "+target.Name)
	}
}
