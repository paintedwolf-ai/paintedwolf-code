package inputs

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/visual"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/publication"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// MaxAskUserPromptRunes caps the length of a question to the person.
const MaxAskUserPromptRunes = 800

// MaxAskUserOptions caps choice options.
const MaxAskUserOptions = 6

const maxAskSecretAgentUseLifetimeSeconds = int64((365 * 24 * time.Hour) / time.Second)

const askUserCompareMin = 2

var askUserCompareLabels = hostmarker.CompareLabels()
var askUserCompareMax = len(askUserCompareLabels)
var askUserReviewOptions = []string{"Approve", "Request changes", "Reject"}

// UserInputRequest is the host input for RequestUserInput.
type UserInputRequest struct {
	Prompt       string
	Purpose      string
	ResponseType wire.FeedbackResponseType
	Options      []string
	// Artifacts identify the material under review.
	Artifacts []string
	// ToolCallID identifies the ask operation.
	ToolCallID string
	// Secret describes protected storage when ResponseType is secret.
	Secret *workflowdef.SecretInputSpec
	// WorkspaceImages reads artifact refs that name project files.
	WorkspaceImages WorkspaceImageReader
}

// UserInputHandle is returned after a question is open.
type UserInputHandle struct {
	PhaseID        string
	Prompt         string
	ResponseType   wire.FeedbackResponseType
	Purpose        string
	RunID          string
	IssuedRevision int64
	Secret         *workflowdef.SecretInputSpec
}

// AskUserReject carries a structured ask rejection.
type AskUserReject struct {
	Code policycode.Code
	Data map[string]any
}

func (e *AskUserReject) Error() string {
	if e == nil {
		return "question rejected"
	}
	return e.Code.String()
}

func askUserReject(code policycode.Code, data map[string]any) error {
	return &AskUserReject{Code: code, Data: data}
}

// preparedQuestion is a question that only has to be stored.
type preparedQuestion struct {
	Prompt       string                       `json:"prompt"`
	Purpose      string                       `json:"purpose"`
	ResponseType wire.FeedbackResponseType    `json:"response_type"`
	Options      []string                     `json:"options,omitempty"`
	ArtifactID   string                       `json:"artifact_id,omitempty"`
	ArtifactIDs  []string                     `json:"artifact_ids,omitempty"`
	Secret       *workflowdef.SecretInputSpec `json:"secret,omitempty"`
	ToolCallID   string                       `json:"tool_call_id,omitempty"`
}

// RequestUserInput asks a person on the session's active run.
func (m *Asks) RequestUserInput(ctx context.Context, sessionID string, req UserInputRequest) (UserInputHandle, error) {
	if m == nil {
		return UserInputHandle{}, fmt.Errorf("workflow manager not configured")
	}
	if sessionID = strings.TrimSpace(sessionID); sessionID == "" {
		return UserInputHandle{}, fmt.Errorf("session_id required")
	}
	question, attached, err := m.prepareQuestion(ctx, sessionID, req)
	if err != nil {
		return UserInputHandle{}, err
	}
	id := uuid.NewString()
	run, err := m.storeQuestion(ctx, sessionID, id, question)
	if err != nil {
		attached.discard(ctx, m.Artifacts)
		return UserInputHandle{}, err
	}
	m.questionOpened(ctx, sessionID, id, run)
	return UserInputHandle{
		PhaseID: id, Prompt: question.Prompt, ResponseType: question.ResponseType, Purpose: question.Purpose,
		RunID: run.ID, IssuedRevision: run.Revision, Secret: question.Secret,
	}, nil
}

func (m *Asks) storeQuestion(ctx context.Context, sessionID, id string, question preparedQuestion) (*wire.WorkflowRun, error) {
	runID, leave, err := m.enterQuestion(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer leave()
	run, err := m.Vars.StampLocked(ctx, runID, openQuestion(id, question))
	if err == nil && run == nil {
		err = askUserReject(policycode.AskUserNoActiveRun, nil)
	}
	return run, err
}

// prepareQuestion completes a question and stores the workspace images it
// shows. A question that could not be asked now stores none.
func (m *Asks) prepareQuestion(ctx context.Context, sessionID string, req UserInputRequest) (preparedQuestion, attachedArtifacts, error) {
	norm, err := normalizeAskUserRequest(req)
	if err != nil {
		return preparedQuestion{}, attachedArtifacts{}, err
	}
	if err := m.checkSecretVariable(ctx, sessionID, norm); err != nil {
		return preparedQuestion{}, attachedArtifacts{}, err
	}
	run, err := m.askableRun(ctx, sessionID)
	if err != nil {
		return preparedQuestion{}, attachedArtifacts{}, err
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return preparedQuestion{}, attachedArtifacts{}, err
	}
	if scaffoldvars.HasPendingUserInput(vars) {
		return preparedQuestion{}, attachedArtifacts{}, askUserReject(policycode.AskUserAlreadyPending, pendingAskRejectData(vars))
	}
	attached, err := m.resolveAskArtifacts(ctx, sessionID, norm.artifactRefs, req.WorkspaceImages)
	if err != nil {
		return preparedQuestion{}, attachedArtifacts{}, err
	}
	norm.attach(attached.ids)
	return preparedQuestion{
		Prompt: norm.prompt, Purpose: norm.purpose, ResponseType: norm.rt, Options: norm.options,
		ArtifactID: norm.artifactID, ArtifactIDs: norm.artifactIDs, Secret: norm.secret, ToolCallID: strings.TrimSpace(req.ToolCallID),
	}, attached, nil
}

func (m *Asks) checkSecretVariable(ctx context.Context, sessionID string, norm normalizedAskUser) error {
	if norm.rt != wire.FeedbackResponseSecret || norm.secret == nil || norm.secret.Variable == "" || m.SecretVariableCheck == nil || m.SessionStore == nil {
		return nil
	}
	sess, err := m.SessionStore.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	root, err := sessiontree.RequireRoot(sess)
	if err != nil {
		return err
	}
	reason, holder, ok, err := m.SecretVariableCheck(ctx, sess.ProjectID, root, norm.secret.Scope, norm.secret.Variable)
	if err != nil || ok {
		return err
	}
	data := map[string]any{"field": "secret.variable", "reason": reason}
	if holder != "" {
		data["secret_variable_holder"] = holder
	}
	return askUserReject(policycode.SecretVariableInvalid, data)
}

// askableRun returns the active run that a question of the session belongs to.
func (m *Asks) askableRun(ctx context.Context, sessionID string) (*wire.WorkflowRun, error) {
	run, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, askUserReject(policycode.AskUserNoActiveRun, nil)
	}
	if approval := m.Approvals.InheritedApprovalSnapshot(ctx, run); approval != nil {
		return nil, askUserReject(policycode.AskUserInheritedBlueprintForbidden, map[string]any{
			"blueprint_status":           approval.Status,
			"inherited_blueprint_status": approval.Status, "inherited_blueprint_approved": approval.Status == string(wire.BlueprintStatusApproved),
			"inherited_parent_run": approval.ParentRunID,
			"parent_run_id":        approval.ParentRunID,
		})
	}
	return run, nil
}

// enterQuestion keeps every other writer of the session's active run out until
// leave is called, and returns the run.
func (m *Asks) enterQuestion(ctx context.Context, sessionID string) (runID string, leave func(), err error) {
	guard := m.Guard(sessionID)
	guard.Lock()
	run, err := m.askableRun(ctx, sessionID)
	if err != nil {
		guard.Unlock()
		return "", nil, err
	}
	unlockVars := m.Vars.Lock(run.ID)
	return run.ID, func() { unlockVars(); guard.Unlock() }, nil
}

// openQuestion stores the question on its run, unless another waits there.
func openQuestion(id string, q preparedQuestion) runstate.VarsMutation {
	return func(_ context.Context, run *wire.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		if scaffoldvars.HasPendingUserInput(vars) {
			return nil, false, askUserReject(policycode.AskUserAlreadyPending, pendingAskRejectData(vars))
		}
		vars = runstate.CloneAskVars(vars)
		if q.ResponseType.IsChoice() {
			vars = runstate.SetDecisionPending(vars, id, q.Prompt, q.Options)
		} else {
			vars = runstate.SetFeedbackPending(vars, id, q.Prompt)
		}
		return runstate.SetCoordinatorAsk(vars, runstate.CoordinatorAsk{
			ID: id, RunID: run.ID, IssuedRevision: run.Revision + 1,
			Prompt: q.Prompt, ResponseType: q.ResponseType, Options: append([]string(nil), q.Options...),
			AllowOther: true, ArtifactID: q.ArtifactID, ArtifactIDs: append([]string(nil), q.ArtifactIDs...),
			Purpose: q.Purpose, ToolCallID: q.ToolCallID, Secret: q.Secret,
			State: runstate.CoordinatorAskPending, CreatedAt: time.Now().UTC(),
		}), true, nil
	}
}

// questionOpened tells who watches for a stored question.
func (m *Asks) questionOpened(ctx context.Context, sessionID, id string, run *wire.WorkflowRun) {
	m.Feedback.NotifyPhasePending(ctx, sessionID, id)
	if m.OnToolAskOpened != nil {
		m.OnToolAskOpened(ctx, sessionID, id)
	}
	m.Publication.PublishSession(ctx, run)
}

// AnnouncePendingAsk appends one card after its tool row commits.
func (m *Asks) AnnouncePendingAsk(ctx context.Context, sessionID string) {
	if m == nil || m.Runs == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	guard := m.Guard(sessionID)
	guard.Lock()
	defer guard.Unlock()

	run, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil {
		return
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return
	}
	phaseID, fb, ok := pendingCoordinatorAskFromVars(vars)
	if !ok {
		return
	}
	_, card := runstate.BuildFeedbackAnnouncement(run, phaseID, fb, vars, runstate.AnnouncementMessageID(run.ID, phaseID))
	if card == nil {
		return
	}
	// The deterministic ID makes appends idempotent.
	msgs, err := m.TranscriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return
	}
	for _, msg := range msgs {
		if msg.ID == card.ID {
			return
		}
	}
	m.Cards.AppendAnnouncement(ctx, sessionID, card)
}

var askUserPurposes = []string{"clarify", "review", "compare"}

// attachedArtifacts are the resolved ids of one ask and the workspace copies
// it stored for them.
type attachedArtifacts struct {
	ids       []string
	projectID string
	copies    []string
}

// discard removes workspace copies of an ask that was not admitted.
func (a attachedArtifacts) discard(ctx context.Context, store visual.Store) {
	if store == nil {
		return
	}
	for _, id := range a.copies {
		_ = store.Discard(ctx, a.projectID, id)
	}
}

// resolveAskArtifacts resolves each ref as an artifact id or evidence handle
// in the session tree, and otherwise as a workspace image path.
func (m *Asks) resolveAskArtifacts(ctx context.Context, sessionID string, refs []string, workspace WorkspaceImageReader) (attachedArtifacts, error) {
	var out attachedArtifacts
	if len(refs) == 0 {
		return out, nil
	}
	if m == nil || m.Artifacts == nil {
		return out, askUserReject(policycode.AskUserArtifactNotFound, map[string]any{"ref": refs[0], "reason": "store_unavailable"})
	}
	root, err := sessiontree.RootOf(ctx, m.SessionStore, sessionID)
	if err != nil {
		return out, err
	}
	for _, ref := range refs {
		id, err := m.resolveAskArtifact(ctx, sessionID, root, ref, workspace, &out)
		if err != nil {
			out.discard(ctx, m.Artifacts)
			return attachedArtifacts{}, err
		}
		out.ids = append(out.ids, id)
	}
	return out, nil
}

func (m *Asks) resolveAskArtifact(ctx context.Context, sessionID, root, ref string, workspace WorkspaceImageReader, out *attachedArtifacts) (string, error) {
	id, res := visual.ResolveRef(ctx, m.Artifacts, root, ref)
	switch {
	case res.IsPresent():
		if mime := res.Meta().Mime; !visual.IsInteractivePreviewMime(mime) {
			return "", askUserReject(policycode.AskUserArtifactUnsupported, map[string]any{
				"ref": ref, "mime": mime, "ask_artifact_mime": mime, "ask_artifact_formats": visual.InteractivePreviewMIMEs(),
			})
		}
		return id, nil
	case res.Reason() == visual.AbsenceForeign:
		return "", askUserReject(policycode.AskUserArtifactForeign, map[string]any{"ref": ref})
	}
	if _, err := uuid.Parse(ref); err == nil || evidence.IsEvidenceHandleToken(ref) || workspace == nil {
		return "", askUserReject(policycode.AskUserArtifactNotFound, map[string]any{"ref": ref, "reason": string(res.Reason())})
	}
	img, err := workspace(ctx, ref)
	if err != nil {
		return "", err
	}
	stored, err := m.Artifacts.Put(ctx, root, visual.Entry{
		Meta: wire.VisualArtifact{
			Mime:    img.Mime,
			Source:  wire.VisualArtifactSourceWorkspace,
			Caption: img.DisplayPath,
		},
		ProducerSessionID: sessionID,
		Bytes:             img.Bytes,
	})
	if err != nil {
		return "", err
	}
	out.projectID = m.sessionProjectID(ctx, sessionID)
	out.copies = append(out.copies, stored.ID)
	return stored.ID, nil
}

func (m *Asks) sessionProjectID(ctx context.Context, sessionID string) string {
	if m == nil || (m.SessionStore == nil || m.TranscriptStore == nil) {
		return ""
	}
	sess, err := m.SessionStore.Get(ctx, strings.TrimSpace(sessionID))
	if err != nil || sess == nil {
		return ""
	}
	return sess.ProjectID
}

type Asks struct {
	Runs                runstate.RunsRepository
	SessionStore        Sessions
	TranscriptStore     Transcript
	Vars                *runstate.Variables
	Publication         *publication.Runs
	Cards               *Cards
	Artifacts           visual.Store
	SecretCapture       SecretCapture
	SecretVariableCheck SecretVariableCheck
	Approvals           AskApprovals
	Feedback            *Feedback
	OnToolAskOpened     func(context.Context, string, string)
	guards              sync.Map
}

func (m *Asks) Guard(sessionID string) *sync.Mutex {
	guard, _ := m.guards.LoadOrStore(sessionID, &sync.Mutex{})
	return guard.(*sync.Mutex)
}
func (m *Asks) ForgetSession(sessionID string) {
	m.guards.Delete(sessionID)
	m.Cards.answered.forget(sessionID)
}
func (m *Asks) CancelPendingAsk(vars map[string]any, reason string) map[string]any {
	ask, ok := runstate.CoordinatorAskPendingFromVars(vars)
	if !ok {
		return nil
	}
	ask.State = runstate.CoordinatorAskCanceled
	ask.ClosedReason = reason
	return runstate.SetCoordinatorAsk(vars, ask)
}
