package turnexecution

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/authorization"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/curation"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/instructions"
	"github.com/lycaon/lycaon/internal/session/postturn"
	"github.com/lycaon/lycaon/internal/session/preparation"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/turnclock"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
	SetSessionStatus(ctx context.Context, id string, status api.SessionStatus) error
}

type Turns interface {
	CloseAnsweredTurn(ctx context.Context, turn store.AnsweredTurn, answer api.Message) error
	ListAnsweredTurns(ctx context.Context, sessionID string) ([]store.AnsweredTurn, error)
	CheckpointTurn(ctx context.Context, turnID, attemptID string, phase store.TurnPhase, checkpointJSON string) error
	SealTurnCloseout(ctx context.Context, commit store.TurnCloseoutCommit) error
}
type Submissions interface {
	FailRefusedPromptsTx(ctx context.Context, tx *sql.Tx, ids []string, failure store.PromptSubmissionFailure) error
}
type Workspace interface {
	WithOverlays(context.Context, *api.Session) (context.Context, error)
	SettingsRoots(context.Context, *api.Session) ([]string, error)
}
type Chats interface {
	UnarchiveOnPrompt(context.Context, *api.Session) error
}
type Guidance interface {
	PendingIDs(context.Context, string) []string
	Emit(context.Context, string, anchor.ID, anchor.Envelope)
}
type Grounding interface{ IsEscalated(string) bool }
type SlashCommands interface {
	TrySlashPrompt(context.Context, string, string, string) (*promptresult.Result, bool, error)
}
type Requests interface {
	AcceptsEmptyRequest(context.Context, string) bool
	PrepareUserRequest(context.Context, string, string) (string, *promptresult.Result, bool, error)
}
type RunControl interface {
	AssertSessionRunnable(context.Context, string) error
}
type Service struct {
	Execution       *execution.Lifetime
	Workspace       Workspace
	Spend           *spendguard.Service
	Transcript      *transcript.Service
	Turns           *execution.Journal
	Chats           Chats
	SubmissionState *submissionstate.Service
	Settlement      *turnsettlement.Service
	Clocks          *turnclock.Service
	Closeouts       *closeouts.Service
	Guidance        Guidance
	Curation        *curation.Service
	Status          *execution.Status
	Instructions    *instructions.Service
	Preparation     *preparation.Service
	Authorization   *authorization.Service
	History         *history.Service
	PostTurn        *postturn.Service
	ToolResults     ToolResults
	owedNotices     func(ctx context.Context, projectID, chatID string) error
	sessionStore    Sessions
	turnStore       Turns
	submissions     Submissions
	llmSvc          *llm.Service
	grounding       Grounding
	workflow        RunControl
	requests        Requests
	slash           SlashCommands
	Coordinator     *coordinator.Runtime
}

// ToolResults restores result rows for settled calls that lost them.
type ToolResults interface {
	ReconcileToolResults(ctx context.Context, sessionID string) error
}

type Components struct {
	Execution       *execution.Lifetime
	Workspace       Workspace
	Spend           *spendguard.Service
	Transcript      *transcript.Service
	Turns           *execution.Journal
	Chats           Chats
	SubmissionState *submissionstate.Service
	Settlement      *turnsettlement.Service
	Clocks          *turnclock.Service
	Closeouts       *closeouts.Service
	Guidance        Guidance
	Curation        *curation.Service
	Status          *execution.Status
	Instructions    *instructions.Service
	Preparation     *preparation.Service
	Authorization   *authorization.Service
	History         *history.Service
	PostTurn        *postturn.Service
	ToolResults     ToolResults
	Submissions     Submissions
}

func New(sessionStore Sessions, turnStore Turns, llmSvc *llm.Service, c Components) *Service {
	return &Service{sessionStore: sessionStore, turnStore: turnStore, submissions: c.Submissions, llmSvc: llmSvc, Execution: c.Execution, Workspace: c.Workspace, Spend: c.Spend, Transcript: c.Transcript, Turns: c.Turns, Chats: c.Chats, SubmissionState: c.SubmissionState, Settlement: c.Settlement, Clocks: c.Clocks, Closeouts: c.Closeouts, Guidance: c.Guidance, Curation: c.Curation, Status: c.Status, Instructions: c.Instructions, Preparation: c.Preparation, Authorization: c.Authorization, History: c.History, PostTurn: c.PostTurn, ToolResults: c.ToolResults}
}
func (m *Service) SetRuntime(runtime *coordinator.Runtime) { m.Coordinator = runtime }

// SetOwedNotices wires the writing of notices that a chat should have had
// before now. A turn writes them ahead of all that it writes itself.
func (m *Service) SetOwedNotices(tell func(ctx context.Context, projectID, chatID string) error) {
	m.owedNotices = tell
}
func (m *Service) SetGrounding(grounding Grounding) { m.grounding = grounding }
func (m *Service) SetControl(workflow RunControl)   { m.workflow = workflow }
func (m *Service) SetRequests(requests Requests)    { m.requests = requests }
func (m *Service) SetSlash(slash SlashCommands)     { m.slash = slash }
func (m *Service) assertRunnable(ctx context.Context, id string) error {
	if m.workflow == nil {
		return nil
	}
	return m.workflow.AssertSessionRunnable(ctx, id)
}

func (m *Service) AcceptsEmpty(ctx context.Context, id string) bool {
	return m != nil && m.requests != nil && m.requests.AcceptsEmptyRequest(ctx, id)
}
