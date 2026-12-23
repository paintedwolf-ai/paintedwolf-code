package terminal

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratch"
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

func TestTerminalSaveAsPreflightAndReplayPrecedeTheRead(t *testing.T) {
	t.Parallel()
	bg := bgprocess.NewRegistry(bgprocess.Config{}, bgprocess.Hooks{})
	for name, handler := range map[string]tools.ToolHandler{
		SnapshotToolName: SnapshotHandler(bg),
		ReadToolName:     ReadHandler(bg),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			outcomes := &termMemOutcomes{records: make(map[string]scratchexport.ExportOutcome)}
			tc := tools.ToolContext{
				Invocation: tools.Invocation{ID: "inv-" + name},
				Identity:   tools.InvocationIdentity{SessionID: "sess-term", MessageID: "m1", ToolCallID: "c1"},
				Host: tools.InvocationHost{
					SessionScratchDir:           t.TempDir(),
					SessionScratchExportMetaDir: t.TempDir(),
					ScratchExport:               scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes),
					MaxToolSpillBytes:           64 << 20,
					AuthorizeScratchWrite:       func(context.Context, scratch.Destination) error { return nil },
				},
				Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			}
			// The terminal does not exist, so any read attempt would be refused
			// as missing; both outcomes below prove the read never started.
			_, err := handler(context.Background(), map[string]any{"id": "missing-term", "save_as": "../escape.json"}, tc)
			if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != policycode.ScratchExportInvalidDestination {
				t.Fatalf("invalid save_as err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
			}
			recorded := `{"id":"t1","saved":{"path":"@scratch/term.json","format":"json","bytes":64,"complete":true}}`
			testutil.FailErr(t, "seed recorded outcome", outcomes.RecordExportOutcome(context.Background(), "sess-term", tc.Invocation.ID, scratchexport.ExportOutcome{
				Destination:  "@scratch/term.json",
				Succeeded:    true,
				ResponseBody: recorded,
			}))
			out, err := handler(context.Background(), map[string]any{"id": "missing-term", "save_as": "term.json"}, tc)
			testutil.FailErr(t, "replay before read", err)
			if out != recorded {
				t.Fatalf("replayed %s = %q, want %q", name, out, recorded)
			}
		})
	}
}
