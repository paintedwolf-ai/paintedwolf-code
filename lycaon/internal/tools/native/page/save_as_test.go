package page

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-rod/rod"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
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

func TestPageSnapshotSaveAsRealCaptureVisualCustodyReplayAndLateFailure(t *testing.T) {
	t.Parallel()
	pages := pagesession.NewRegistry(pagesession.Config{})
	held := &browser.HeldPage{
		Page:  &rod.Page{},
		Mount: &browser.CaptureFetch{},
	}
	t.Cleanup(func() {
		held.Page = nil
		pages.Close(context.Background())
	})
	entry, err := pages.Open(context.Background(), "sess-page", held)
	testutil.FailErr(t, "pages.Open", err)

	var captureCalls atomic.Int32
	handler := tools.WithSaveAs(SnapshotToolName, snapshotHandlerWith(pages, nil, func(_ context.Context, _ *pagesession.Entry, opts browser.SnapshotOpts) (browser.CaptureResult, error) {
		captureCalls.Add(1)
		return browser.CaptureResult{
			FinalURL: "https://app.example.test/dashboard",
			Mime:     "image/png",
			Width:    1280,
			Height:   720,
			Bytes:    []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a},
			Caption:  opts.Caption,
			State:    json.RawMessage(`{"url":"https://app.example.test/dashboard","title":"Dashboard"}`),
			Snapshot: json.RawMessage(`{"title":"Dashboard","text":"rendered-dashboard-body"}`),
		}, nil
	}))
	scratchDir := t.TempDir()
	hostMetaDir := t.TempDir()
	outcomes := &pageMemOutcomes{records: make(map[string]scratchexport.ExportOutcome)}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	makeTC := func(invID string, maxSpill int) (tools.ToolContext, *tools.ToolInvocationOut) {
		out := &tools.ToolInvocationOut{}
		return tools.ToolContext{
			Invocation: tools.Invocation{ID: invID},
			Identity:   tools.InvocationIdentity{SessionID: "sess-page", MessageID: "m1", ToolCallID: invID},
			Host: tools.InvocationHost{
				SessionScratchDir:           scratchDir,
				SessionScratchExportMetaDir: hostMetaDir,
				ScratchExport:               svc,
				MaxToolSpillBytes:           maxSpill,
				AuthorizeScratchWrite:       func(context.Context, scratch.Destination) error { return nil },
			},
			Effects: tools.InvocationEffects{Out: out},
		}, out
	}

	// 1. Invalid save_as fails BEFORE capture (captureCalls == 0).
	tcBad, _ := makeTC("inv-page-bad", 64<<20)
	_, err = handler(context.Background(), map[string]any{"id": entry.ID, "save_as": "../escape.json"}, tcBad)
	rej := toolrejection.AsToolReject(err)
	if rej == nil || rej.Code != policycode.ScratchExportInvalidDestination {
		t.Fatalf("invalid save_as err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
	}
	if captureCalls.Load() != 0 {
		t.Fatalf("invalid preflight still captured page (%d calls)", captureCalls.Load())
	}

	// 2. Real successful authorized export through SnapshotHandler:
	// preserves visual attachment, saves native state/snapshot/artifact refs,
	// and binds CustodyExternal + ExternalUntrusted + ExactMappingValid=false.
	tcOK, outOK := makeTC("inv-page-1", 64<<20)
	rawOut, err := handler(context.Background(), map[string]any{
		"id":      entry.ID,
		"caption": "Dashboard view",
		"save_as": "page-snap.json",
	}, tcOK)
	testutil.FailErr(t, "page_snapshot save_as", err)
	if captureCalls.Load() != 1 {
		t.Fatalf("expected 1 page capture, got %d", captureCalls.Load())
	}
	if outOK.Visual == nil || outOK.Visual.Source != api.VisualArtifactSourceCapture || len(outOK.Visual.Bytes) == 0 {
		t.Fatalf("page_snapshot save_as lost visual attachment: %+v", outOK.Visual)
	}
	var env struct {
		ID       string                     `json:"id"`
		FinalURL string                     `json:"final_url"`
		Mime     string                     `json:"mime"`
		Width    int                        `json:"width"`
		Height   int                        `json:"height"`
		Saved    scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal page saved envelope", json.Unmarshal([]byte(rawOut), &env))
	if env.ID != entry.ID || env.FinalURL != "https://app.example.test/dashboard" || env.Mime != "image/png" || env.Width != 1280 || env.Height != 720 || env.Saved.Path != "$scratch/page-snap.json" || !env.Saved.Complete {
		t.Fatalf("unexpected page_snapshot saved envelope: %+v", env)
	}
	savedRaw, err := os.ReadFile(filepath.Join(scratchDir, "page-snap.json"))
	testutil.FailErr(t, "read saved page-snap.json", err)
	if !strings.Contains(string(savedRaw), "rendered-dashboard-body") || !strings.Contains(string(savedRaw), `"mime":"image/png"`) {
		t.Fatalf("saved page-snap.json missing native state/artifact fields: %s", string(savedRaw))
	}
	assess, err := svc.Inspect(hostMetaDir, scratchDir, "sess-page", "page-snap.json")
	testutil.FailErr(t, "inspect page-snap.json custody", err)
	if !assess.Found || assess.Custody != scratchexport.CustodyExternal || !assess.ExternalUntrusted || assess.ExactMappingValid {
		t.Fatalf("unexpected page-snap.json custody: %+v", assess)
	}

	// 3. Same-occurrence replay after removing saved file does NOT recapture or recreate!
	testutil.FailErr(t, "remove page-snap.json", os.Remove(filepath.Join(scratchDir, "page-snap.json")))
	replayed, err := handler(context.Background(), map[string]any{
		"id":      entry.ID,
		"caption": "Dashboard view",
		"save_as": "page-snap.json",
	}, tcOK)
	testutil.FailErr(t, "page_snapshot replay", err)
	if replayed != rawOut {
		t.Fatalf("replayed page_snapshot differed:\ngot:  %s\nwant: %s", replayed, rawOut)
	}
	if captureCalls.Load() != 1 {
		t.Fatalf("replay recaptured page: calls=%d, want 1", captureCalls.Load())
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "page-snap.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("replay recreated removed page-snap.json: %v", statErr)
	}

	// 4. Late publication failure (tiny ceiling) preserves original page_snapshot
	// result with export_error attached AND preserves visual attachment!
	tcLate, outLate := makeTC("inv-page-late", 16)
	lateOut, err := handler(context.Background(), map[string]any{
		"id":      entry.ID,
		"caption": "Dashboard view",
		"save_as": "page-late.json",
	}, tcLate)
	testutil.FailErr(t, "page_snapshot late failure must preserve original result", err)
	if !strings.Contains(lateOut, "rendered-dashboard-body") || !strings.Contains(lateOut, `"export_error"`) {
		t.Fatalf("late publication failure lost original result or export_error: %s", lateOut)
	}
	if outLate.Visual == nil || len(outLate.Visual.Bytes) == 0 {
		t.Fatalf("late publication failure lost visual attachment")
	}
}
