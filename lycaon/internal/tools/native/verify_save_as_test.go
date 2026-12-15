package native_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

type verifyOutcomeStore struct {
	mu      sync.Mutex
	records map[string]scratchexport.ExportOutcome
}

func (s *verifyOutcomeStore) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[sessionID+"\x00"+invocationID] = outcome
	return nil
}

func (s *verifyOutcomeStore) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[sessionID+"\x00"+invocationID]
	return rec, ok, nil
}

func TestVerifySaveAsSingleRunPreservesExecutionReceiptAndReplays(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	scratchDir := t.TempDir()
	hostMetaDir := t.TempDir()
	outcomes := &verifyOutcomeStore{records: make(map[string]scratchexport.ExportOutcome)}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	// Counter file incremented each time the verify command actually executes.
	var declaredCalls int
	tool := &native.VerifyTool{
		Programs: f.Runtime,
		DeclaredCommand: func(string) string {
			declaredCalls++
			return "printf 'verify-ok'"
		},
	}

	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) {
		tc.Invocation.ID = "inv-verify-1"
		tc.Effects.Out = out
		tc.Host.SessionScratchDir = scratchDir
		tc.Host.SessionScratchExportMetaDir = hostMetaDir
		tc.Host.ScratchExport = svc
		tc.Host.MaxToolSpillBytes = 64 << 20
		tc.Host.AuthorizeScratchWrite = func(context.Context, scratchexport.Destination) error { return nil }
	}

	// 1. Preflight traversal refusal rejects BEFORE executing verify.
	_, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "../escape.json"}, tool.Run)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != "SCRATCH_EXPORT_INVALID_DESTINATION" {
		t.Fatalf("traversal err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
	}
	if declaredCalls != 0 {
		t.Fatalf("preflight refusal still executed verify (%d calls)", declaredCalls)
	}

	// 2. Single synchronous verify run exports JSON to scratch while preserving
	// out.SourceRun execution receipt and CustodyLocal / ExactMappingValid=false.
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify.json"}, tool.Run)
	testutil.FailErr(t, "verify save_as", err)
	if declaredCalls != 1 {
		t.Fatalf("expected 1 verify execution, got %d", declaredCalls)
	}
	if out.SourceRun == nil || !out.SourceRun.IsCheck || out.SourceRun.Verdict != api.SourceVerdictPassed {
		t.Fatalf("verify save_as lost execution receipt: %+v", out.SourceRun)
	}
	var env struct {
		Tool    string                     `json:"tool"`
		Verdict string                     `json:"verdict"`
		Saved   scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal verify saved envelope", json.Unmarshal([]byte(raw), &env))
	if env.Tool != "verify" || env.Saved.Path != "@scratch/verify.json" || !env.Saved.Complete {
		t.Fatalf("unexpected verify saved envelope: %+v", env)
	}
	savedBytes, err := os.ReadFile(filepath.Join(scratchDir, "verify.json"))
	testutil.FailErr(t, "read verify.json", err)
	if len(savedBytes) == 0 {
		t.Fatalf("expected non-empty saved verify.json")
	}
	assess, err := svc.Inspect(hostMetaDir, scratchDir, f.Session, "verify.json", true)
	testutil.FailErr(t, "inspect verify.json custody", err)
	if !assess.Found || assess.Custody != scratchexport.CustodyLocal || assess.ExactMappingValid {
		t.Fatalf("unexpected verify.json custody: %+v", assess)
	}

	// 3. Same-occurrence replay after removing verify.json returns the recorded
	// bounded response WITHOUT re-executing verify or recreating the file!
	testutil.FailErr(t, "remove verify.json", os.Remove(filepath.Join(scratchDir, "verify.json")))
	replayed, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify.json"}, tool.Run)
	testutil.FailErr(t, "verify save_as replay", err)
	if replayed != raw {
		t.Fatalf("replayed verify response differed:\ngot:  %s\nwant: %s", replayed, raw)
	}
	if declaredCalls != 1 {
		t.Fatalf("replay re-executed verify: calls=%d, want 1", declaredCalls)
	}
}
