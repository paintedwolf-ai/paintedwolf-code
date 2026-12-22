package worker

import (
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/pkg/api"
)

// executionFailure keeps upstream HTML and local network paths out of worker receipts.
func (q *SQLQueue) executionFailure(task *api.WorkerTask, err error, retry bool) (string, *api.WorkerFailure) {
	if err == nil {
		return "", nil
	}
	var rendered *api.WorkerFailure
	if q.failureCatalog != nil {
		v := q.failureCatalog.RenderExecuteFailure(err)
		rendered = &v
	}
	var claimRefusal *ClaimRefusalError
	if errors.As(err, &claimRefusal) && claimRefusal.Refusal != "" {
		if rendered == nil {
			rendered = &api.WorkerFailure{Code: ExecuteFailureCode(err)}
		}
		rendered.NextRefused = claimRefusal.Refusal
		return err.Error(), rendered
	}
	var route, msg string
	var status int
	window := false
	if e, ok := failure.AsProviderServer(err); ok {
		route, status, window = e.ProviderID, e.Status, true
	} else if e, ok := failure.AsProviderRateLimited(err); ok {
		route, status = e.ProviderID, e.Status
	} else if e, ok := failure.AsProviderOverloaded(err); ok {
		route, status = e.ProviderID, e.Status
	} else if e, ok := providerretry.AsProviderRequestRejected(err); ok {
		route, status = e.ProviderID, e.Status
	} else if e, ok := failure.AsProviderUnreachable(err); ok {
		route, window = e.ProviderID, true
	} else if httpclient.Unreachable(err) {
		window = true
	} else {
		return err.Error(), rendered
	}
	if status != 0 {
		msg = fmt.Sprintf("Provider gateway returned HTTP %d.", status)
	} else {
		msg = "The provider route could not be reached."
	}
	if rendered == nil {
		rendered = &api.WorkerFailure{Code: ExecuteFailureCode(err)}
	}
	rendered.ProviderRoute = route
	rendered.UpstreamStatus = status
	if retry && window {
		// At least ten seconds separates attempts even on a fast gateway failure.
		base := 10 * time.Second << min(max(task.Attempt-1, 0), 2)
		h := fnv.New32a()
		_, _ = h.Write([]byte(task.ClaimToken))
		jitter := time.Duration(h.Sum32()%2001) * time.Millisecond
		wait := max(base+jitter, failure.DeclaredRetryAfter(err))
		rendered.RetryNotBeforeMs = q.store.now().Add(wait).UnixMilli()
	}
	return msg, rendered
}
