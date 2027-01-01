package guidance

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolreach"
)

var (
	guidanceRendererMu sync.RWMutex
	guidanceRenderer   *prompts.GuidanceRenderer
)

// SetGuidanceRenderer installs the process-wide pongo guidance and utility renderers.
func SetGuidanceRenderer(renderer *prompts.GuidanceRenderer) {
	guidanceRendererMu.Lock()
	guidanceRenderer = renderer
	guidanceRendererMu.Unlock()
	if renderer != nil {
		prompts.SetUtilityPromptRenderer(prompts.NewUtilityPromptRenderer(renderer.Engine()))
	} else {
		prompts.SetUtilityPromptRenderer(nil)
	}
}

// RenderGuidance renders an allowlisted structural guidance template guidance/{ref}.md.
func RenderGuidance(ctx context.Context, ref string, data map[string]any) (string, error) {
	guidanceRendererMu.RLock()
	renderer := guidanceRenderer
	guidanceRendererMu.RUnlock()
	if renderer == nil {
		return "", fmt.Errorf("guidance renderer not configured")
	}
	block, err := renderer.Render(ctx, ref, data)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(block), nil
}

// RenderGuidanceWithReach renders guidance/{ref}.md against a frozen toolreach.Request.
func RenderGuidanceWithReach(ctx context.Context, reach toolreach.Request, ref string, occurrence map[string]any) (string, error) {
	guidanceRendererMu.RLock()
	renderer := guidanceRenderer
	guidanceRendererMu.RUnlock()
	if renderer == nil {
		return "", fmt.Errorf("guidance renderer not configured")
	}
	block, err := renderer.RenderWithReach(ctx, reach, ref, occurrence)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(block), nil
}

// RenderHintFields renders what/why/fix for a hint from its registered fields.
func RenderHintFields(ctx context.Context, code string, entry HintEntry, data map[string]any, resolve NextStepsResolver) (what, why, fix string) {
	view := NormalizeRejectCodeView(code, entry)
	data = withPackWords(entry, view, withHintNextSteps(ctx, code, view, data, resolve))
	return renderFieldTemplate(view.What, data),
		renderFieldTemplate(view.Cause, data),
		renderFieldTemplate(view.Fix, data)
}

// ProgressReceiptMessage writes a receipt's outcome in the pack's words. The
// update is already stored, so a missing text leaves the receipt's fields.
func ProgressReceiptMessage(ctx context.Context, facts map[string]any) string {
	text, err := RenderGuidance(ctx, "enrich/progress-receipt", facts)
	if err != nil {
		slog.WarnContext(ctx, "progress receipt message", "error", err)
		return ""
	}
	return strings.TrimSpace(text)
}
