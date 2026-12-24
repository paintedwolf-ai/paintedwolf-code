package forbiddencalls

import "github.com/lycaon/lycaon/test/contract/invariants"

var workerRounds = []invariants.Invariant{{
	// A job without a round belongs to no worker, so its chat and its result
	// reach nobody. SendRound enqueues a job only together with its round.
	Name:    "worker-jobs-are-enqueued-with-their-round",
	Anchors: []invariants.Anchor{invariants.Decl("internal/worker", "WorkerQueue.Enqueue"), invariants.Func("internal/worker", "SendRound")},
	Check: func(r *invariants.Run) {
		requireMethodBoundary(r, "internal/worker", "WorkerQueue", "Enqueue", "internal/worker", "SendRound", "internal", "cmd")
	},
}}
