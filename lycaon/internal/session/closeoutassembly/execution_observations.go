package closeoutassembly

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/runeclamp"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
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
	root, err := sessiontree.RootOf(ctx, m.sessionStore, sessionID)
	if err != nil {
		return progress.Snapshot{}, err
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
		if loaded, err := m.ProgressSnapshot(ctx, sessionID); err == nil {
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
	for _, message := range messages[api.UserIntentBoundary(messages):] {
		result := message.ToolResult
		if result != nil && slices.Contains(result.RecordsChanged, string(recordrelations.Plan)) {
			updatedInTurn = true
		}
	}
	if updatedInTurn && snapshot != nil && !snapshot.Missing() {
		out.ModelChecklist = runeclamp.FitBytes(strings.TrimSpace(snapshot.RenderMarkdown()), 800)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, ""
	}
	return out, string(raw)
}
