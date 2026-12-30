package promptsource

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/limits"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/closeoutassembly"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/session/turnnudges"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type Closeout struct {
	Batch              *batchcontrol.Service
	Closeout           *closeoutassembly.Service
	Closeouts          *closeouts.Service
	Evidence           *closeoutevidence.Service
	MidTurnNoteRepairs store.MidTurnNoteRepairRepository
	Guards             *turnguards.Service
	Hints              *guidance.HintConfig
	Nudges             *turnnudges.Service
	Policy             *policyfacts.Service
	Rejects            *guidance.StaticRejectFormatter
	RenderRepairKick   func(context.Context, prompts.Reader, string, map[string]any) (string, error)
	RenderKick         func(context.Context, prompts.Reader, string, map[string]any) (string, error)
	Reports            ReportDocuments
	Verification       *verification.Service
}

func (m *Closeout) Build() promptloop.CloseoutDeps {
	deps := promptloop.CloseoutDeps{
		RejectFmt:     m.Rejects,
		HintConfig:    m.Hints,
		HintNextSteps: tools.HintNextStepsResolver(m.Policy.Pipeline.Rules()),
		EvaluateContentAnchor: func(ctx context.Context, sess *api.Session, anchor string, observation oar.ContentObservation, tool string, args map[string]any) (*guidance.Refusal, bool) {
			reject, blocked, err := m.Policy.ContentBlock(ctx, sess, anchor, observation, tool, args)
			if err != nil {
				return guidance.NewRefusal(policycode.Code{}, err.Error()), true
			}
			return reject, blocked
		},
		EvaluateCloseoutBlock: func(ctx context.Context, sess *api.Session, gc *oar.GuardContext) (*oar.Decision, error) {
			return m.Policy.CloseoutBlock(ctx, sess, gc)
		},
		EvaluateMidTurnNote: func(ctx context.Context, sess *api.Session, gc *oar.GuardContext) error {
			return m.Policy.MidTurnNoteFeedback(ctx, sess, gc)
		},
	}
	deps.TurnCloseoutNudge = m.Nudges.Closeout
	deps.IterationRunwayNudge = m.Nudges.IterationRunway
	deps.BeforeFinishNoToolTurn = m.Guards.BeforeFinish
	deps.CheckReportEligibility = m.Guards.CheckReportEligibility
	deps.AssertCompletion = m.Guards.AssertCompletion
	deps.OnGroundedSynthesisAccepted = func(ctx context.Context, _ *api.Session, sessionID string) {
		m.Batch.AcceptSynthesis(ctx, sessionID)
	}
	deps.EvidenceLedger = m.Evidence
	deps.ProgressSnapshot = func(ctx context.Context, sessionID string) (progress.Snapshot, error) {
		if m == nil || m.Closeout == nil {
			return progress.Snapshot{}, nil
		}
		return m.Closeout.ProgressSnapshot(ctx, sessionID)
	}
	deps.MidTurnNoteRepairs = m.MidTurnNoteRepairs
	deps.MaxCloseoutCitationGroundingRetries = limits.DefaultCitationGroundingRetries
	deps.RenderHostKick = m.RenderKick
	deps.RenderRepairKick = m.RenderRepairKick
	deps.BeginCloseoutIntent = m.Closeouts.BeginIntent
	deps.RecordGroundingFriction = m.Closeouts.RecordGroundingFriction
	deps.NoteCloseoutGroundingReject = m.Closeouts.NoteCloseoutGroundingReject
	deps.ResumeCloseoutWork = m.Closeouts.ResumeWork
	deps.CloseoutStallState = m.Closeouts.CloseoutStallState

	if m.Reports != nil {
		deps.CheckRunReportDocument = m.Reports.CheckRunReportDocument
	}
	if m.Verification != nil {
		deps.VerificationSummary = m.Verification.VerificationSummary
	}
	deps.ClearCloseoutStall = m.Closeouts.ClearCloseoutStall
	deps.AssembleLedgerCloseout = func(ctx context.Context, sessionID, surfaceID string, forcedBy []string, draft guidance.CloseoutDraft, retryCount int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
		return m.Closeout.Assemble(ctx, sessionID, surfaceID, forcedBy, draft, retryCount)
	}
	deps.CitationRoots = func(ctx context.Context, sess *api.Session) evidence.CitationRoots {
		if m == nil || sess == nil {
			return evidence.CitationRoots{}
		}
		roots, err := m.Closeout.CitationRoots(ctx, sess)
		if err != nil {
			return evidence.CitationRoots{}
		}
		return roots
	}

	return deps
}
