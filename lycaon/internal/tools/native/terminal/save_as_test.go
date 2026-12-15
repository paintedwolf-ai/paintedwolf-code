package terminal

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type termMemOutcomes struct {
	mu      sync.Mutex
	records map[string]scratchexport.ExportOutcome
}

func (m *termMemOutcomes) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[sessionID+"\x00"+invocationID] = outcome
	return nil
}

func (m *termMemOutcomes) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[sessionID+"\x00"+invocationID]
	return rec, ok, nil
}

func TestTerminalSnapshotSaveAsPreflightAndReplayBeforeCapture(t *testing.T) {
	t.Parallel()
	bg := bgprocess.NewRegistry(bgprocess.Config{}, bgprocess.Hooks{})
	handler := SnapshotHandler(bg)

	scratchDir := t.TempDir()
	hostMetaDir := t.TempDir()
	outcomes := &termMemOutcomes{records: make(map[string]scratchexport.ExportOutcome)}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	tc := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-term-1"},
		Identity:   tools.InvocationIdentity{SessionID: "sess-term", MessageID: "m1", ToolCallID: "c1"},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: hostMetaDir,
			ScratchExport:               svc,
			MaxToolSpillBytes:           64 << 20,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// 1. Invalid save_as fails BEFORE LookupPTY/capture.
	_, err := handler(context.Background(), map[string]any{"id": "missing-term", "save_as": "../escape.json"}, tc)
	rej := toolrejection.AsToolReject(err)
	if rej == nil || rej.Code != "SCRATCH_EXPORT_INVALID_DESTINATION" {
		t.Fatalf("invalid save_as err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
	}

	// 2. Recorded same-occurrence outcome replays BEFORE LookupPTY/capture!
	recorded := `{"id":"t1","observe":"screen","saved":{"path":"@scratch/term.json","format":"json","bytes":64,"complete":true}}`
	testutil.FailErr(t, "seed recorded outcome", outcomes.RecordExportOutcome(context.Background(), "sess-term", "inv-term-1", scratchexport.ExportOutcome{
		Destination:  "@scratch/term.json",
		Succeeded:    true,
		ResponseBody: recorded,
	}))
	out, err := handler(context.Background(), map[string]any{"id": "missing-term", "save_as": "term.json"}, tc)
	testutil.FailErr(t, "terminal_snapshot replay before capture", err)
	if out != recorded {
		t.Fatalf("replayed terminal_snapshot = %q, want %q", out, recorded)
	}
}
