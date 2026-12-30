package page

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/browserengine/browsertest"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestActHandlerRetainsOriginalIndexAndCompletedEffects(t *testing.T) {
	if testing.Short() {
		t.Skip("browser capture")
	}
	browsertest.SkipIfNoBrowser(t)
	root := t.TempDir()
	testutil.FailErr(t, "write page fixture", os.WriteFile(filepath.Join(root, "index.html"), []byte(`<button id="save" onclick="this.textContent='Saved'">Save</button>`), 0o600))
	pool := browser.NewPool("")
	pool.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(pool.Close)
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	t.Cleanup(func() { pages.Close(t.Context()) })
	held, err := browser.OpenHeld(t.Context(), pool, browser.OpenOpts{ProjectDir: root})
	testutil.FailErr(t, "open test page", err)
	entry, err := pages.Open(t.Context(), "batch", held)
	testutil.FailErr(t, "register test page", err)
	_, err = ActHandler(pages, nil)(t.Context(), map[string]any{
		"id": entry.ID,
		"actions": []any{
			map[string]any{"type": "click", "selector": "#save"},
			map[string]any{"type": "click", "selector": "#missing"},
		},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "batch"},
	})
	var rejection *toolrejection.ToolReject
	if !errors.As(err, &rejection) || rejection.Code != policycode.CaptureActionFailed {
		t.Fatalf("tool rejection = %v", err)
	}
	raw, err := json.Marshal(rejection.Data)
	testutil.FailErr(t, "marshal rejection details", err)
	var details struct {
		Index     int `json:"index"`
		Completed []struct {
			Index int `json:"index"`
		} `json:"completed_actions"`
		Controls []struct {
			Text string `json:"text"`
		} `json:"interactive_controls"`
	}
	testutil.FailErr(t, "decode rejection details", json.Unmarshal(raw, &details))
	if details.Index != 1 || len(details.Completed) != 1 || details.Completed[0].Index != 0 {
		t.Fatalf("batch identities = %s", raw)
	}
	if len(details.Controls) != 1 || details.Controls[0].Text != "Saved" {
		t.Fatalf("completed effect missing from current state: %s", raw)
	}
}

func TestActHandlerWithRecordingScreensActionResults(t *testing.T) {
	if testing.Short() {
		t.Skip("browser capture")
	}
	browsertest.SkipIfNoBrowser(t)
	const (
		ordinary = "ordinary-recorded-title"
		secret   = "recorded-action-secret-value"
	)
	root := t.TempDir()
	html := `<!doctype html><html><head><title>` + ordinary + ` ` + secret + `</title></head>` +
		`<body><button id="save" onclick="this.textContent='Saved'">Save</button></body></html>`
	testutil.FailErr(t, "write page fixture", os.WriteFile(filepath.Join(root, "index.html"), []byte(html), 0o600))

	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Secret: secret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
			Source: secretmatch.SourceRememberedMatch, NonDisclosable: true,
		}}
	})
	pool := browser.NewPool("")
	pool.SetCaptureProjector(captureprojection.New(matcher, nil))
	t.Cleanup(pool.Close)
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	t.Cleanup(func() { pages.Close(t.Context()) })
	held, err := browser.OpenHeld(t.Context(), pool, browser.OpenOpts{ProjectDir: root})
	testutil.FailErr(t, "open test page", err)
	entry, err := pages.Open(t.Context(), "recorded-screen", held)
	testutil.FailErr(t, "register test page", err)

	raw, err := ActHandler(pages, nil)(t.Context(), map[string]any{
		"id": entry.ID,
		"actions": []any{
			map[string]any{"type": "click", "selector": "#save"},
		},
		"record": map[string]any{
			"tail_ms": 0,
		},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "recorded-screen"},
	})
	testutil.FailErr(t, "page_act with record", err)

	var out struct {
		ActionResults []json.RawMessage `json:"action_results"`
	}
	testutil.FailErr(t, "decode page_act result", json.Unmarshal([]byte(raw), &out))
	if len(out.ActionResults) != 1 {
		t.Fatalf("action_results = %s, want 1 entry", raw)
	}
	actionText := string(out.ActionResults[0])
	if strings.Contains(actionText, secret) {
		t.Fatalf("unscreened secret leaked in recorded action_results: %s", actionText)
	}
	if !strings.Contains(actionText, ordinary) {
		t.Fatalf("ordinary text missing from recorded action_results: %s", actionText)
	}
}
