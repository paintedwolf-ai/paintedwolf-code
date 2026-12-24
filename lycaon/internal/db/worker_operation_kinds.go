package db

// Worker operation kinds that receipt cleanup tells apart. An abort's receipts
// carry its batch_id; its outcome is what finishes it.
const (
	WorkerOperationBatchAbortIntent  = "topology_batch_abort_intent"
	WorkerOperationBatchAbortWorker  = "topology_worker_batch_abort"
	WorkerOperationBatchAbortJob     = "topology_batch_abort_job"
	WorkerOperationBatchAbortOutcome = "topology_batch_abort_outcome"
	WorkerOperationCloseWorker       = "close_worker"
)
