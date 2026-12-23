package webresearch

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type memOutcomeStore struct {
	mu      sync.Mutex
	records map[string]scratchexport.ExportOutcome
}

func newMemOutcomeStore() *memOutcomeStore {
	return &memOutcomeStore{records: make(map[string]scratchexport.ExportOutcome)}
}

func (m *memOutcomeStore) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[sessionID+"\x00"+invocationID] = outcome
	return nil
}

func (m *memOutcomeStore) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[sessionID+"\x00"+invocationID]
	return rec, ok, nil
}

func isRejectCode(err error, code policycode.Code) bool {
	var rej *toolrejection.ToolReject
	return errors.As(err, &rej) && rej.Code == code
}

//nolint:funlen // End-to-end fetch_url save_as preflight, full-slice export, replay, and negative controls.
func TestFetchURLSaveAsFullSliceAndControls(t *testing.T) {
	recordGate(t, true)
	var hits atomic.Int32
	longBody := strings.Repeat("line-of-extracted-document-content\n", 400)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(longBody))
	}))
	defer srv.Close()

	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	outcomes := newMemOutcomeStore()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	var producerCalls atomic.Int32
	reg := tools.NewDefaultRegistry()
	crawler := NewCrawler(func(ctx context.Context, req outboundhttp.Request) (outboundhttp.Response, error) {
		producerCalls.Add(1)
		return loopbackOnlyExchange(ctx, req)
	})
	crawler.interval = 0
	testutil.FailErr(t, "register fetch_url", registerFetchTool(reg, ToolDeps{
		Crawler:     crawler,
		FetchBudget: NewFetchBudget(DefaultFetchURLLimits()),
	}))

	baseCtx := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-fetch-1"},
		Identity: tools.InvocationIdentity{
			SessionID:  "sess-fetch",
			MessageID:  "msg-1",
			ToolCallID: "call-1",
		},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: hostMetaRoot,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
			MaxToolSpillBytes:           64 << 20,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// 1. Negative control: absent authorizer fails closed BEFORE any HTTP fetch.
	noAuthCtx := baseCtx
	noAuthCtx.Host.AuthorizeScratchWrite = nil
	_, err := reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "noauth.txt",
	}, noAuthCtx)
	if !isRejectCode(err, policycode.ScratchExportWriteDenied) {
		t.Fatalf("absent authorizer err = %v, want SCRATCH_EXPORT_WRITE_DENIED", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP server hit %d times with absent authorizer, want 0", hits.Load())
	}

	// 2. Negative control: stale offer (save_as absent from frozen offered schema) fails BEFORE fetch.
	staleCtx := baseCtx
	staleCtx.Turn.TurnOfferedToolSchemas = map[string]map[string]any{
		"fetch_url": {"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}},
	}
	_, err = reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "stale.txt",
	}, staleCtx)
	if !isRejectCode(err, policycode.ScratchExportWriteDenied) {
		t.Fatalf("stale offer err = %v, want SCRATCH_EXPORT_WRITE_DENIED", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP server hit %d times on stale offer, want 0", hits.Load())
	}

	// 3. Negative control: untrusted invocation identity (bare ToolCallID without
	// MessageID/Invocation.ID) fails BEFORE fetch.
	untrustedIDCtx := baseCtx
	untrustedIDCtx.Invocation.ID = ""
	untrustedIDCtx.Identity.MessageID = ""
	_, err = reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "untrusted-id.txt",
	}, untrustedIDCtx)
	if !isRejectCode(err, policycode.ScratchExportInvalidDestination) {
		t.Fatalf("untrusted identity err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP server hit %d times on untrusted identity, want 0", hits.Load())
	}

	// 4. Negative control: traversal destination fails BEFORE any HTTP fetch.
	_, err = reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "../escape.txt",
	}, baseCtx)
	if !isRejectCode(err, policycode.ScratchExportInvalidDestination) {
		t.Fatalf("traversal err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP server hit %d times on invalid save_as, want 0", hits.Load())
	}

	// 5. Negative control: Ask / read-only write denial fails BEFORE any HTTP fetch.
	askCtx := baseCtx
	askCtx.Source.ReadOnly = true
	_, err = reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "denied.txt",
	}, askCtx)
	if !isRejectCode(err, policycode.ScratchExportWriteDenied) {
		t.Fatalf("read-only err = %v, want SCRATCH_EXPORT_WRITE_DENIED", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP server hit %d times on read-only save_as, want 0", hits.Load())
	}

	// 6. Full extracted document export (no offset/limit) saves full body with no inline body,
	// records normalized SaveAsEffect on Effects.Out, and replays cleanly on the same tc.Invocation.ID!
	rawOut, err := reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "@scratch/full.txt",
	}, baseCtx)
	testutil.FailErr(t, "fetch_url full save_as", err)
	if baseCtx.Effects.Out.SaveAsEffect == nil || baseCtx.Effects.Out.SaveAsEffect.NormalizedPath != "@scratch/full.txt" {
		t.Fatalf("expected normalized SaveAsEffect recorded on Effects.Out, got %+v", baseCtx.Effects.Out.SaveAsEffect)
	}
	if strings.Contains(rawOut, "line-of-extracted-document-content") {
		t.Fatalf("inline response leaked exported body: %s", rawOut)
	}
	var receiptEnv struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal saved envelope", json.Unmarshal([]byte(rawOut), &receiptEnv))
	if receiptEnv.Saved.Path != "@scratch/full.txt" || receiptEnv.Saved.Format != scratchexport.FormatText || !receiptEnv.Saved.Complete {
		t.Fatalf("unexpected saved summary: %+v", receiptEnv.Saved)
	}
	if hits.Load() != 1 {
		t.Fatalf("initial fetch hits = %d, want 1", hits.Load())
	}

	// 6a. Replay through the ACTUAL execution boundary (reg.Execute -> PreflightSaveAs)
	// with the exact same tc.Invocation.ID while the file is present: returns the
	// recorded durable outcome with ZERO additional HTTP producer invocations!
	replay1Out, err := reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "@scratch/full.txt",
	}, baseCtx)
	testutil.FailErr(t, "fetch_url same-occurrence replay (file present)", err)
	if hits.Load() != 1 || producerCalls.Load() != 1 {
		t.Fatalf("same-occurrence replay re-invoked producer: hits=%d producerCalls=%d, want 1", hits.Load(), producerCalls.Load())
	}
	var replay1Env struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal replay1 envelope", json.Unmarshal([]byte(replay1Out), &replay1Env))
	if replay1Env.Saved.Path != receiptEnv.Saved.Path || replay1Env.Saved.Bytes != receiptEnv.Saved.Bytes {
		t.Fatalf("replay1 receipt mismatch: got %+v want %+v", replay1Env.Saved, receiptEnv.Saved)
	}

	// 6b. Different occurrence targeting the same existing file collides BEFORE producer!
	otherOccCtx := baseCtx
	otherOccCtx.Invocation.ID = "inv-fetch-different"
	otherOccCtx.Identity.ToolCallID = "call-other"
	_, err = reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "@scratch/full.txt",
	}, otherOccCtx)
	if !isRejectCode(err, policycode.ScratchExportDestinationExists) {
		t.Fatalf("different occurrence collision err = %v, want SCRATCH_EXPORT_DESTINATION_EXISTS", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("collision invoked producer: hits = %d, want 1", hits.Load())
	}

	savedBytes, err := os.ReadFile(filepath.Join(scratchRoot, "full.txt"))
	testutil.FailErr(t, "read saved full.txt", err)
	if string(savedBytes) != longBody {
		t.Fatalf("saved full.txt length = %d, want %d", len(savedBytes), len(longBody))
	}
	assess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-fetch", "full.txt", true)
	testutil.FailErr(t, "inspect full.txt custody", err)
	if !assess.Found || !assess.ExternalUntrusted || assess.Custody != scratchexport.CustodyExternal || !assess.ExactMappingValid {
		t.Fatalf("unexpected custody for fetch_url export: %+v", assess)
	}

	// 6c. Remove the original file, then replay through the ACTUAL execution
	// boundary with the same tc.Invocation.ID: returns the recorded outcome,
	// does NOT re-invoke the producer, and does NOT recreate the deleted file!
	testutil.FailErr(t, "remove original full.txt", os.Remove(filepath.Join(scratchRoot, "full.txt")))
	replay2Out, err := reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "@scratch/full.txt",
	}, baseCtx)
	testutil.FailErr(t, "fetch_url same-occurrence replay (file removed)", err)
	if hits.Load() != 1 || producerCalls.Load() != 1 {
		t.Fatalf("replay after removal re-invoked producer: hits=%d producerCalls=%d, want 1", hits.Load(), producerCalls.Load())
	}
	var replay2Env struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal replay2 envelope", json.Unmarshal([]byte(replay2Out), &replay2Env))
	if replay2Env.Saved.Path != receiptEnv.Saved.Path || replay2Env.Saved.Bytes != receiptEnv.Saved.Bytes {
		t.Fatalf("replay2 receipt mismatch: got %+v want %+v", replay2Env.Saved, receiptEnv.Saved)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchRoot, "full.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("replay must NOT recreate deleted file, lstat err = %v", statErr)
	}

	// 6d. Authorization remains enforced even on same-occurrence replay!
	revokedReplayCtx := baseCtx
	revokedReplayCtx.Host.AuthorizeScratchWrite = func(context.Context, scratchexport.Destination) error {
		return scratchexport.ErrWriteNotAuthorized
	}
	_, err = reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "@scratch/full.txt",
	}, revokedReplayCtx)
	if !isRejectCode(err, policycode.ScratchExportWriteDenied) {
		t.Fatalf("revoked authorization on replay err = %v, want SCRATCH_EXPORT_WRITE_DENIED", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("revoked replay invoked producer: hits = %d, want 1", hits.Load())
	}

	// 7. Explicit offset/limit selects exact 1-based line slice from cached version (no extra HTTP fetch!).
	sliceCtx := baseCtx
	sliceCtx.Invocation.ID = "inv-fetch-2"
	sliceCtx.Identity.ToolCallID = "call-2"
	_, err = reg.Run(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"offset":  2,
		"limit":   3,
		"save_as": "slice.txt",
	}, sliceCtx)
	testutil.FailErr(t, "fetch_url slice save_as", err)
	if hits.Load() != 1 {
		t.Fatalf("expected cached fetch with 1 total HTTP hit, got %d", hits.Load())
	}
	sliceBytes, err := os.ReadFile(filepath.Join(scratchRoot, "slice.txt"))
	testutil.FailErr(t, "read slice.txt", err)
	wantSlice := strings.Join([]string{
		"line-of-extracted-document-content",
		"line-of-extracted-document-content",
		"line-of-extracted-document-content",
	}, "\n")
	if string(sliceBytes) != wantSlice {
		t.Fatalf("slice.txt = %q, want %q", string(sliceBytes), wantSlice)
	}
}

func TestFetchURLImageSaveAsReturnsExplicitExportFailureWithoutLosingVisual(t *testing.T) {
	recordGate(t, true)
	// Minimal valid 1x1 PNG.
	png1x1 := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d,
		0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89, 0x00, 0x00, 0x00,
		0x0a, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00, 0x00, 0x00, 0x00, 0x49,
		0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png1x1)
	}))
	defer srv.Close()

	scratchRoot := t.TempDir()
	metaRoot := t.TempDir()
	outcomes := scratchexport.FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return metaRoot, nil }}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	reg := tools.NewDefaultRegistry()
	crawler := NewCrawler(func(ctx context.Context, req outboundhttp.Request) (outboundhttp.Response, error) {
		return loopbackOnlyExchange(ctx, req)
	})
	crawler.interval = 0
	testutil.FailErr(t, "register fetch_url", registerFetchTool(reg, ToolDeps{
		Crawler:     crawler,
		FetchBudget: NewFetchBudget(DefaultFetchURLLimits()),
	}))

	tc := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-img-1"},
		Identity:   tools.InvocationIdentity{SessionID: "sess-img", ToolCallID: "call-img-1"},
		Effects:    tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: metaRoot,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
			MaxToolSpillBytes:           64 << 20,
		},
	}

	raw, err := reg.Run(t.Context(), "fetch_url", map[string]any{
		"url":     srv.URL + "/pixel.png",
		"save_as": "pixel.txt",
	}, tc)
	testutil.FailErr(t, "fetch_url image with save_as", err)
	if hits.Load() != 1 {
		t.Fatalf("HTTP hits = %d, want 1", hits.Load())
	}
	if tc.Effects.Out.Visual == nil || len(tc.Effects.Out.Visual.Bytes) == 0 {
		t.Fatal("fetch_url image with save_as lost visual capture")
	}
	var env map[string]any
	testutil.FailErr(t, "decode image export fallback", json.Unmarshal([]byte(raw), &env))
	if env["mode"] != "visual" {
		t.Fatalf("expected visual receipt preserved, got %+v", env)
	}
	expErr, ok := env["export_error"].(map[string]any)
	if !ok || expErr["code"] != "SCRATCH_EXPORT_INVALID_FORMAT" || expErr["operation_completed"] != true {
		t.Fatalf("expected explicit SCRATCH_EXPORT_INVALID_FORMAT export_error, got %+v", env["export_error"])
	}
	// Replay must return the exact recorded outcome without re-fetching.
	replay, err := reg.Run(t.Context(), "fetch_url", map[string]any{
		"url":     srv.URL + "/pixel.png",
		"save_as": "pixel.txt",
	}, tc)
	testutil.FailErr(t, "replay fetch_url image save_as", err)
	if hits.Load() != 1 {
		t.Fatalf("replay re-fetched image: HTTP hits = %d, want 1", hits.Load())
	}
	if replay != raw {
		t.Fatalf("replay output differed from initial fallback:\ngot:  %s\nwant: %s", replay, raw)
	}
}
