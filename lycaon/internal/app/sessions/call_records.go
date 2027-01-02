package sessions

import (
	"context"

	sessionexecution "github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// callRecords reads what a call left with its owner: a program its output and
// changes, and a call that starts a worker's round the worker.
type callRecords struct {
	*toolhost.CommandServices
	workers *workerrecords.Store
}

func (r callRecords) CompletedCall(ctx context.Context, sessionID string, receipt api.InvocationReceipt) (sessionexecution.CompletedCall, error) {
	if toolcontract.IsClass(receipt.Tool, toolcontract.ClassStartsWorkerRound) {
		name, _, err := r.workers.NameByJob(ctx, receipt.Evidence.OwnerRef)
		return sessionexecution.CompletedCall{Worker: name}, err
	}
	output, changed, err := r.StoredResult(ctx, sessionID, receipt)
	return sessionexecution.CompletedCall{Output: output, Changed: changed}, err
}
