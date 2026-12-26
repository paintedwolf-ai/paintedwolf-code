package worker

import (
	"fmt"
	"hash/fnv"
	"time"

	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/pkg/api"
)

// executionFailure keeps upstream HTML and local network paths out of worker
// receipts. outage says that the provider's route did not answer.
func executionFailure(renderer ExecuteFailureRenderer, err error) (msg string, rendered *api.WorkerFailure, outage bool) {
	if err == nil {
		return "", nil, false
	}
	if renderer != nil {
		v := renderer.RenderExecuteFailure(err)
		rendered = &v
	}
	var route string
	var status int
	if e, ok := failure.AsProviderServer(err); ok {
		route, status, outage = e.ProviderID, e.Status, true
	} else if e, ok := failure.AsProviderRateLimited(err); ok {
		route, status = e.ProviderID, e.Status
	} else if e, ok := failure.AsProviderOverloaded(err); ok {
		route, status = e.ProviderID, e.Status
	} else if e, ok := providerretry.AsProviderRequestRejected(err); ok {
		route, status = e.ProviderID, e.Status
	} else if e, ok := failure.AsProviderUnreachable(err); ok {
		route, outage = e.ProviderID, true
	} else if httpclient.Unreachable(err) {
		outage = true
	} else {
		return err.Error(), rendered, false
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
	return msg, rendered, outage
}

// outagePause leaves at least ten seconds between attempts on a route that
// does not answer, even when the gateway fails at once. It grows with the
// attempts spent; the one whose report was accepted no longer counts, but it
// did fail.
func outagePause(claimed *api.WorkerTask, spent int, err error) time.Duration {
	base := 10 * time.Second << min(max(spent-1, 0), 2)
	h := fnv.New32a()
	_, _ = h.Write([]byte(claimed.ClaimLease.ClaimToken))
	jitter := time.Duration(h.Sum32()%2001) * time.Millisecond
	return max(base+jitter, failure.DeclaredRetryAfter(err))
}
