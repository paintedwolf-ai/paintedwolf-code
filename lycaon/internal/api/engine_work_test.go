package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/enginework"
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
