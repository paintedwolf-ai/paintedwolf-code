package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/enginework"
	"github.com/lycaon/lycaon/internal/workcount"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Two reads bracket work: no counter falls or disappears, a goroutine started
// between them is counted, and each read counts as one request for its operation.
func TestEngineWorkCountsWorkBetweenReads(t *testing.T) {
	srv := newTestServer(t)
	read := func() wire.EngineWork {
		response := httptest.NewRecorder()
		srv.ServeHTTP(response, newAuthedRequest(http.MethodGet, "/v1/diagnostics/work", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("engine work status %d", response.Code)
		}
		var work wire.EngineWork
		if err := json.Unmarshal(response.Body.Bytes(), &work); err != nil {
			t.Fatalf("decode engine work: %v", err)
		}
		return work
	}
	before := read()
	done := make(chan struct{})
	go close(done)
	<-done
	after := read()
	if before.Format != enginework.Format || after.Format != enginework.Format {
		t.Fatalf("format %d then %d, want %d", before.Format, after.Format, enginework.Format)
	}
	if before.Gauges["runtime"]["goroutines"] <= 0 {
		t.Fatalf("goroutines gauge %d", before.Gauges["runtime"]["goroutines"])
	}
	if !maps.Equal(before.Gauges["broker_capacity"], backgroundwork.Process().Capacity()) {
		t.Fatalf("broker capacity gauge %v, want the process broker's %v", before.Gauges["broker_capacity"], backgroundwork.Process().Capacity())
	}
	if !maps.Equal(before.Gauges["declared_waits"], workcount.DeclaredWaits()) || before.Gauges["declared_waits"][operationSearch.ID+"."+string(workcount.WaitWatcherSettle)] != 1 {
		t.Fatalf("declared waits gauge %v, want the declared %v with one watcher settle per search", before.Gauges["declared_waits"], workcount.DeclaredWaits())
	}
	if after.Counters["runtime"]["goroutines_created"] <= before.Counters["runtime"]["goroutines_created"] {
		t.Fatalf("goroutines created %d then %d", before.Counters["runtime"]["goroutines_created"], after.Counters["runtime"]["goroutines_created"])
	}
	if got := after.Counters["api_requests"][operationGetEngineWork.ID] - before.Counters["api_requests"][operationGetEngineWork.ID]; got != 1 {
		t.Fatalf("one engine work read between two reads counted %d requests", got)
	}
	for subsystem, names := range before.Counters {
		for name, value := range names {
			next, ok := after.Counters[subsystem][name]
			if !ok || next < value {
				t.Fatalf("counter %s.%s went from %d to %d (present %v)", subsystem, name, value, next, ok)
			}
		}
	}
}

// A request counts as started when its route matches and completed when its
// handler returns; an event stream counts as opened and closed instead.
func TestOperationCountsStartAndCompletion(t *testing.T) {
	request := generatedOperation{ID: "countedRequestTest", Method: http.MethodGet, Path: "/v1/counted"}
	stream := generatedOperation{ID: "countedStreamTest", Method: http.MethodGet, Path: "/v1/counted/stream", Streams: true}
	// The counters are process-wide, so each check measures this test's own operations.
	startedBefore, completedBefore := apiRequests.Count(request.ID), apiRequestsCompleted.Count(request.ID)
	var startedInHandler, completedInHandler int64
	var operationInHandler string
	countOperation(request, func(_ http.ResponseWriter, r *http.Request) {
		startedInHandler = apiRequests.Count(request.ID) - startedBefore
		completedInHandler = apiRequestsCompleted.Count(request.ID) - completedBefore
		operationInHandler = workcount.OperationOf(r.Context())
	})(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/counted", nil))
	if startedInHandler != 1 || completedInHandler != 0 {
		t.Fatalf("inside its handler the request counted %d started and %d completed", startedInHandler, completedInHandler)
	}
	if operationInHandler != request.ID {
		t.Fatalf("the handler's waits count under %q, want %q", operationInHandler, request.ID)
	}
	if started, completed := apiRequests.Count(request.ID)-startedBefore, apiRequestsCompleted.Count(request.ID)-completedBefore; started != 1 || completed != 1 {
		t.Fatalf("an answered request counted %d started and %d completed", started, completed)
	}
	openedBefore, closedBefore, requestsBefore := apiStreamsOpened.Count(stream.ID), apiStreamsClosed.Count(stream.ID), apiRequests.Count(stream.ID)
	countOperation(stream, func(http.ResponseWriter, *http.Request) {})(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/counted/stream", nil))
	opened, closed, requests := apiStreamsOpened.Count(stream.ID)-openedBefore, apiStreamsClosed.Count(stream.ID)-closedBefore, apiRequests.Count(stream.ID)-requestsBefore
	if opened != 1 || closed != 1 || requests != 0 {
		t.Fatalf("a stream counted %d opened, %d closed and %d requests", opened, closed, requests)
	}
}
