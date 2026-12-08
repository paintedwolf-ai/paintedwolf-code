package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	wire "github.com/lycaon/lycaon/pkg/api"
)

// Two reads bracket work: counts never fall, and a goroutine started between
// them is counted.
func TestEngineWorkCountsWorkBetweenReads(t *testing.T) {
	srv := newTestServer(t)
	read := func() wire.EngineWork {
		response := httptest.NewRecorder()
		srv.handleGetEngineWork(response, httptest.NewRequest(http.MethodGet, "/v1/diagnostics/work", nil))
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
	if before.Goroutines <= 0 || after.GoroutinesCreated <= before.GoroutinesCreated {
		t.Fatalf("goroutines %d, created %d then %d", before.Goroutines, before.GoroutinesCreated, after.GoroutinesCreated)
	}
	cumulative := [][2]int64{
		{before.GcCycles, after.GcCycles}, {before.ProcessLaunches, after.ProcessLaunches},
		{before.StoreStatements, after.StoreStatements}, {before.StoreTransactions, after.StoreTransactions},
		{before.SourceChangeFlushes, after.SourceChangeFlushes}, {before.SourceChangesFlushed, after.SourceChangesFlushed},
		{before.ScanDispatches, after.ScanDispatches},
	}
	for i, pair := range cumulative {
		if pair[1] < pair[0] {
			t.Fatalf("cumulative count %d fell from %d to %d", i, pair[0], pair[1])
		}
	}
}
