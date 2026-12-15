package page

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type pageMemOutcomes struct {
	mu      sync.Mutex
	records map[string]scratchexport.ExportOutcome
}

func (m *pageMemOutcomes) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[sessionID+"\x00"+invocationID] = outcome
	return nil
}

func (m *pageMemOutcomes) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[sessionID+"\x00"+invocationID]
	return rec, ok, nil
}

func TestPageSnapshotSaveAsPreflightAndReplayBeforeCapture(t *testing.T) {
	t.Parallel()
	pages := pagesession.NewRegistry(pagesession.Config{})
	handler := SnapshotHandler(pages, nil)

	scratchDir := t.TempDir()
	hostMetaDir := t.TempDir()
	outcomes := &pageMemOutcomes{records: make(map[string]scratchexport.ExportOutcome)}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	tc := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-page-1"},
		Identity:   tools.InvocationIdentity{SessionID: "sess-page", MessageID: "m1", ToolCallID: "c1"},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: hostMetaDir,
			ScratchExport:               svc,
			MaxToolSpillBytes:           64 << 20,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// 1. Invalid save_as fails BEFORE requirePage/capture (NOT PAGE_NOT_FOUND).
	_, err := handler(context.Background(), map[string]any{"id": "missing-page", "save_as": "../escape.json"}, tc)
	rej := toolrejection.AsToolReject(err)
	if rej == nil || rej.Code != "SCRATCH_EXPORT_INVALID_DESTINATION" {
		t.Fatalf("invalid save_as err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
	}

	// 2. Recorded same-occurrence outcome replays BEFORE requirePage/capture!
	recorded := `{"id":"p1","saved":{"path":"@scratch/snap.json","format":"json","bytes":42,"complete":true}}`
	testutil.FailErr(t, "seed recorded outcome", outcomes.RecordExportOutcome(context.Background(), "sess-page", "inv-page-1", scratchexport.ExportOutcome{
		Destination:  "@scratch/snap.json",
		Succeeded:    true,
		ResponseBody: recorded,
	}))
	out, err := handler(context.Background(), map[string]any{"id": "missing-page", "save_as": "snap.json"}, tc)
	testutil.FailErr(t, "page_snapshot replay before capture", err)
	if out != recorded {
		t.Fatalf("replayed page_snapshot = %q, want %q", out, recorded)
	}
}
