package guidance

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestTerminalOpenFzfRefusalsResolveRegisteredGuidance(t *testing.T) {
	SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := LoadHintConfigStock()
	testutil.FailErr(t, "load stock hint registry", err)

	terminalOpenCodes := []string{
		"FZF_AUTHORITY_REVOKED",
		"FZF_CLIPBOARD_REFUSED",
		"FZF_EFFECT_REFUSED",
		"FZF_EXEC_REFUSED",
		"FZF_FILE_BUDGET_EXCEEDED",
		"FZF_HISTORY_REFUSED",
		"FZF_LISTEN_REFUSED",
		"FZF_OPTS_FILE_REFUSED",
		"FZF_POPUP_REFUSED",
		"FZF_WALKER_LIMIT",
		"FZF_WALKER_REFUSED",
	}
	for _, code := range terminalOpenCodes {
		entry, ok := hints.HintCodes[code]
		if !ok {
			t.Fatalf("missing stock guidance entry for %s", code)
		}
		if !slices.Contains(entry.Tools, "terminal_open") {
			t.Fatalf("guidance entry %s selector.tools=%v missing terminal_open", code, entry.Tools)
		}
		rendered, err := RenderUnifiedRejectBlock(t.Context(), code, entry, map[string]any{"tool": "terminal_open"})
		testutil.FailErr(t, "render "+code, err)
		if !strings.Contains(rendered, "`terminal_open()`") {
			t.Fatalf("rendered guidance for %s did not bind terminal_open: %s", code, rendered)
		}
	}

	reqEntry, ok := hints.HintCodes["FZF_TERMINAL_REQUIRED"]
	if !ok {
		t.Fatal("missing stock guidance entry for FZF_TERMINAL_REQUIRED")
	}
	if !slices.Contains(reqEntry.Tools, "command") {
		t.Fatalf("FZF_TERMINAL_REQUIRED selector.tools=%v missing command", reqEntry.Tools)
	}
	rendered, err := RenderUnifiedRejectBlock(t.Context(), "FZF_TERMINAL_REQUIRED", reqEntry, map[string]any{"tool": "command"})
	testutil.FailErr(t, "render FZF_TERMINAL_REQUIRED", err)
	if !strings.Contains(rendered, "`command()`") {
		t.Fatalf("rendered guidance for FZF_TERMINAL_REQUIRED did not bind command: %s", rendered)
	}
}
