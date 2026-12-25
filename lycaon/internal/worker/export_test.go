package worker

// Reads and Store give the tests of a job's life through its landing, which
// stand outside the package, the parts a queue is made of.
func (q *SQLQueue) Reads() *TaskReads { return q.reads }

func (q *SQLQueue) Store() *SQLStore { return q.store }

// CancellationResultForJob is the result a stopped round settles with.
var CancellationResultForJob = cancellationResultForJob
