package closeoutassembly

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/runeclamp"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type SourceVerification interface {
	AssemblyVerificationSummary(context.Context, *api.Session, []api.Message) *api.CompletionReportVerificationSummary
}

func (m *Service) SetSourceVerification(source SourceVerification) { m.sourceVerification = source }

// ProgressSnapshot returns the run's stored progress checklist for sessionID.
func (m *Service) ProgressSnapshot(ctx context.Context, sessionID string) (progress.Snapshot, error) {
	if m == nil || m.progress == nil {
		return progress.Snapshot{}, nil
	}
	root := sessiontree.RootID(ctx, m.sessionStore, sessionID)
	if strings.TrimSpace(root) == "" {
		return progress.Snapshot{}, nil
	}
	return m.progress.Snapshot(ctx, root)
}

func (m *Service) executionObservations(ctx context.Context, sessionID string) (*modelcall.CloseoutObservations, string) {
	if m.sessionStore == nil || m.transcriptStore == nil || m.evidenceStore == nil {
		return nil, ""
	}
	messages, err := m.transcriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return nil, ""
	}
	var summary *api.CompletionReportVerificationSummary
	if m.sourceVerification != nil {
		sess, err := m.sessionStore.Get(ctx, sessionID)
		if err == nil && sess != nil {
			summary = m.sourceVerification.AssemblyVerificationSummary(ctx, sess, messages)
		}
	}
	var snapshot *progress.Snapshot
	if m.progress != nil {
		root := sessiontree.RootID(ctx, m.sessionStore, sessionID)
		if loaded, err := m.progress.Snapshot(ctx, root); err == nil {
			snapshot = &loaded
		}
	}
	return executionObservationPayload(messages, summary, snapshot)
}

// Checklist rows remain model-authored and cannot establish source freshness.
func executionObservationPayload(messages []api.Message, summary *api.CompletionReportVerificationSummary, snapshot *progress.Snapshot) (*modelcall.CloseoutObservations, string) {
	if summary == nil {
		return nil, ""
	}
	out := &modelcall.CloseoutObservations{VerificationSummary: summary}
	updatedInTurn := false
	var fallbackRows []progress.Row
	for _, message := range messages[api.UserIntentBoundary(messages):] {
		result := message.ToolResult
		if result == nil || result.Tool != toolcontract.ToolUpdateProgress || result.Outcome != api.ToolResultOutcomeCompleted {
			continue
		}
		updatedInTurn = true
		if rows := extractToolResultRows(message.Content); len(rows) > 0 {
			fallbackRows = rows
		}
	}
	if updatedInTurn {
		var rendered string
		if snapshot != nil && !snapshot.Missing() {
			rendered = snapshot.RenderMarkdown()
		} else if len(fallbackRows) > 0 {
			rendered = progress.RenderMarkdown(fallbackRows)
		}
		out.ModelChecklist = runeclamp.ClampBytes(strings.TrimSpace(rendered), 800)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, ""
	}
	return out, string(raw)
}

func extractToolResultRows(output string) []progress.Row {
	output = strings.TrimSpace(output)
	if output == "" {
		return nil
	}
	var payload struct {
		Snapshot struct {
			Rows []progress.Row `json:"rows"`
		} `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(output), &payload); err != nil {
		return nil
	}
	return payload.Snapshot.Rows
}
