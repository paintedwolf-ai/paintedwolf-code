package migrations

import _ "embed"

// The statements revision 5 runs to extend the worker tables that
// WorkerRecords creates. Revision5 fixes their order.
var (
	//go:embed worker_round_brief.sql
	workerRoundBriefSQL []byte
	//go:embed worker_round_settlement.sql
	workerRoundSettlementSQL []byte
	//go:embed worker_stopping_and_bounds.sql
	workerStoppingAndBoundsSQL []byte
	//go:embed worker_parent_generations.sql
	workerParentGenerationsSQL []byte
	//go:embed worker_reply_requests.sql
	workerReplyRequestsSQL []byte
	//go:embed worker_assignment_state.sql
	workerAssignmentStateSQL []byte
	//go:embed open_results_index.sql
	openResultsIndexSQL []byte
)

// WorkerRoundBrief records each worker round's brief. Existing rounds keep an
// empty brief: nothing typed says which brief they started from.
func WorkerRoundBrief() Part { return sqlPart(workerRoundBriefSQL, 0) }

// WorkerRoundSettlement records how each worker round started and what
// followed its settlement.
func WorkerRoundSettlement() Part { return sqlPart(workerRoundSettlementSQL, 0) }

// WorkerStoppingAndBounds stores each worker's results_ahead bound and
// worker-level stop request timestamp on the workers row.
func WorkerStoppingAndBounds() Part { return sqlPart(workerStoppingAndBoundsSQL, 0) }

// WorkerParentGenerations adds sessions.worker_generation, a durable monotonic
// generation per parent session. It starts at 0, and triggers increment it in
// the same transaction as each relevant worker mutation.
func WorkerParentGenerations() Part { return sqlPart(workerParentGenerationsSQL, 0) }

// WorkerReplyRequests adds multi-target reply links and reply request
// lifecycle tracking for worker messages.
func WorkerReplyRequests() Part { return sqlPart(workerReplyRequestsSQL, 0) }

// WorkerAssignmentState creates the worker_assignment_state view summarizing
// each worker's assignment readiness inputs once for all queue and notice
// readers.
func WorkerAssignmentState() Part { return sqlPart(workerAssignmentStateSQL, 0) }

// OpenResultsIndex indexes every completed result that waits for the coordinator,
// so results that conflict with their landed base are found with the others.
func OpenResultsIndex() Part { return sqlPart(openResultsIndexSQL, recoveryStorageWriteBytes) }
