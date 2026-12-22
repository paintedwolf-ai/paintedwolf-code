package worker

import (
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/pkg/api"
)

// claimAdmissionError wraps a transient error during continuation claim
// admission so Retry applies the queue's retry_not_before_ms backoff.
type claimAdmissionError struct{ err error }

func (e *claimAdmissionError) Error() string { return e.err.Error() }
func (e *claimAdmissionError) Unwrap() error { return e.err }

func retryNotBeforeMs(now time.Time, task *api.WorkerTask, err error) int64 {
	// At least ten seconds separates attempts even on a fast failure.
	base := 10 * time.Second << min(max(task.Attempt-1, 0), 2)
	h := fnv.New32a()
	_, _ = h.Write([]byte(task.ClaimToken))
	jitter := time.Duration(h.Sum32()%2001) * time.Millisecond
	wait := max(base+jitter, failure.DeclaredRetryAfter(err))
	return now.Add(wait).UnixMilli()
}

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
		return strings.TrimSpace(rendered.Message), rendered
	}
	var claimRetry *claimAdmissionError
	if errors.As(err, &claimRetry) {
		if rendered == nil {
			rendered = &api.WorkerFailure{Code: ExecuteFailureCode(err)}
		}
		if retry {
			rendered.RetryNotBeforeMs = retryNotBeforeMs(q.store.now(), task, err)
		}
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
		rendered.RetryNotBeforeMs = retryNotBeforeMs(q.store.now(), task, err)
	}
	return msg, rendered
}
