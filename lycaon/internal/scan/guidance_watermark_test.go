package scan

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/prompts"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestGuidanceProviderRecordsWatermarkOnlyAfterSuccessfulRender(t *testing.T) {
	store := authorityTestStore(t)
	coord := newTestCoordinator(t, store, nil)
	root := t.TempDir()
	now := time.Now().UTC()
	rec := api.CodeScan{
		ID:            "scan-watermark-1",
		CanonicalPath: root,
		ScannerID:     "sast",
		Categories:    []api.ScanCategory{api.ScanCategorySecurity},
		Status:        api.CodeScanStatusComplete,
		CreatedAt:     now,
	}
	testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), rec, nil, ""))
	testdbseed.InsertSession(t, store.DB(), "sess-wm", testdbseed.DefaultProjectID)
	_, err := store.DB().ExecContext(t.Context(), `
		INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES ('sess-wm', ?, ?)
	`, rec.ID, now.Format(time.RFC3339))
	testutil.FailErr(t, "bind session", err)
	_, err = store.DB().ExecContext(t.Context(), `
		UPDATE code_scans SET guidance_json = '[{"code":"G1","file":"a.go","message":"check input","fix":"sanitize","count":2}]' WHERE id = ?
	`, rec.ID)
	testutil.FailErr(t, "seed guidance", err)

	provider := NewGuidanceProvider(coord, scancfg.AgentBudgetConfig{MaxHintsPerInjection: 2})
	base := []api.Message{{Role: api.MessageRoleUser, Content: "continue"}}

	// Without an inject renderer, Prepend cannot render and must not record a watermark.
	if got := provider.Prepend(t.Context(), "sess-wm", base); len(got) != 1 {
		t.Fatalf("unrendered Prepend = %d messages, want 1", len(got))
	}

	// Once a renderer is wired, the same guidance must be injected on the next call.
	provider.SetInjectRenderer(prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rendered := provider.Prepend(t.Context(), "sess-wm", base)
	if len(rendered) != 2 || rendered[0].Role != api.MessageRoleSystem {
		t.Fatalf("rendered Prepend = %+v, want injected system guidance after prior render failure", rendered)
	}

	// After a successful render, unchanged guidance is suppressed.
	if suppressed := provider.Prepend(t.Context(), "sess-wm", base); len(suppressed) != 1 {
		t.Fatalf("repeat Prepend = %d messages, want 1 (suppressed after successful render)", len(suppressed))
	}
}
