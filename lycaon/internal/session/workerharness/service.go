package workerharness

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type Transcript interface {
	ScreenSessionText(ctx context.Context, sessionID, text string) string
	Append(ctx context.Context, id string, msgs ...api.Message) error
}

type Evidence interface {
	CommitEvidenceToolOutput(ctx context.Context, sessionID, projectDir, toolName string, args map[string]any, output evidence.ToolOutput, artifactID string, check evidence.DeliveryCheck) (string, string, error)
}
type Profiles interface {
	PromptToolProfile(context.Context, *api.Session) (string, error)
}
type Context interface {
	Build(context.Context, *api.Session, string, inject.Machine) (tools.ToolContext, error)
}
type Workspaces interface {
	Enrich(context.Context, *api.Session, tools.ToolContext) (tools.ToolContext, error)
}
type Workspace interface {
	ActivePath(context.Context, *api.Session) (string, error)
}
type Tools interface {
	Run(context.Context, string, map[string]any, tools.ToolContext) (string, error)
}
type Verification interface {
	RecordSourceRunEvidence(context.Context, string, *api.Session, string, tools.SourceRunCapture)
	WorkerSourceRuns(context.Context, string) ([]workercompletion.WorkerInvocationReceipt, error)
	SourceVerifyCommand(context.Context, string) string
	WorkerRevision(context.Context, *api.WorkerTask) workercompletion.SourceRevision
}
type SourceProof func(context.Context, *api.WorkerTask, []workercompletion.WorkerInvocationReceipt, string, workercompletion.SourceRevision) (workercompletion.WorkerCompletionProof, error)

type Service struct {
	transcript Transcript
	evidenceStore   Evidence
	invocations     invocation.Recorder
	Profiles        Profiles
	Context         Context
	Workspaces      Workspaces
	Workspace       Workspace
	tools           Tools
	Verification    Verification
	proof           SourceProof
}

func New(transcript Transcript, evidenceStore Evidence, profiles Profiles, context Context, workspaces Workspaces, workspace Workspace, tools Tools, verification Verification, proof SourceProof) *Service {
	return &Service{transcript: transcript, evidenceStore: evidenceStore, Profiles: profiles, Context: context, Workspaces: workspaces, Workspace: workspace, tools: tools, Verification: verification, proof: proof}
}

// SetInvocations wires durable invocation receipts for harness tool executions.
func (m *Service) SetInvocations(recorder invocation.Recorder) {
	if m != nil {
		m.invocations = recorder
	}
}
