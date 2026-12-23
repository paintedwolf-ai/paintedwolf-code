package promptloop

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

type secretStorageOverlay struct {
	stored    api.Message
	transient api.Message
}

// storageChanges reports whether the durable transcript policy would change msg.
func (l *turnProjection) storageChanges(ctx context.Context, msg api.Message) bool {
	_, transient := l.storageSafeMessage(ctx, msg)
	return transient != nil
}

func (l *turnProjection) storageSafeMessage(ctx context.Context, msg api.Message) (api.Message, *api.Message) {
	if l == nil || l.Deps.RedactMessageForStorage == nil {
		return msg, nil
	}
	stored, changed := l.Deps.RedactMessageForStorage(ctx, msg)
	if !changed {
		return stored, nil
	}
	transient := msg
	return stored, &transient
}

// transientMessageFromStored preserves durable host metadata while restoring
// only the raw text needed by the next provider-bound secret decision. raw
// carries the row's evidence tags already.
// A delivery-rejected stored row (such as TOOL_RESULT_TOO_LARGE) is never
// resurrected with raw bytes.
func transientMessageFromStored(stored api.Message, raw *api.Message) api.Message {
	if raw == nil {
		return stored
	}
	if stored.ToolResult != nil && stored.ToolResult.Outcome == api.ToolResultOutcomeRejected {
		return stored
	}
	out := stored
	// Restored raw bytes are not redacted, so the stored spans do not apply.
	out.HostSecretRedaction = raw.HostSecretRedaction
	out.Content = raw.Content
	out.ContentParts = append([]api.MessageContentPart(nil), raw.ContentParts...)
	out.ToolCalls = append([]api.ToolCall(nil), raw.ToolCalls...)
	if stored.ToolResult != nil && raw.ToolResult != nil {
		clone := *stored.ToolResult
		clone.Content = raw.ToolResult.Content
		clone.ToolArgs = raw.ToolResult.ToolArgs
		out.ToolResult = &clone
	}
	return out
}

func (st *promptLoopTurnState) rememberSecretStorageOverlay(stored, transient api.Message) {
	if st == nil || strings.TrimSpace(stored.ID) == "" {
		return
	}
	if st.secretStorageOverlays == nil {
		st.secretStorageOverlays = make(map[string]secretStorageOverlay)
	}
	st.secretStorageOverlays[stored.ID] = secretStorageOverlay{stored: stored, transient: transient}
}

func (st *promptLoopTurnState) applySecretStorageOverlays(history []api.Message) []api.Message {
	if st == nil || len(st.secretStorageOverlays) == 0 {
		return history
	}
	for i := range history {
		if overlay, ok := st.secretStorageOverlays[history[i].ID]; ok {
			// Compaction may have advanced the stored copy since registration; keep
			// the latest one and restore raw fields onto it.
			overlay.stored = history[i]
			overlay.transient = transientMessageFromStored(history[i], &overlay.transient)
			st.secretStorageOverlays[history[i].ID] = overlay
			history[i] = overlay.transient
		}
	}
	return history
}

func (st *promptLoopTurnState) clearSecretStorageOverlays() {
	if st == nil || len(st.secretStorageOverlays) == 0 {
		return
	}
	for i := range st.history {
		if overlay, ok := st.secretStorageOverlays[st.history[i].ID]; ok {
			st.history[i] = overlay.stored
		}
	}
	clear(st.secretStorageOverlays)
}

func (st *promptLoopTurnState) hasSecretStorageOverlays() bool {
	return st != nil && len(st.secretStorageOverlays) > 0
}
