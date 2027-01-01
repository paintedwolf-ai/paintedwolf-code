package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/visual"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// registerHarnessRoutes registers authenticated controls for an isolated harness.
func (s *HarnessControl) registerHarnessRoutes() {
	s.harness = s.HarnessPreparation.requireHarnessServices()
	s.router.Route("/harness", func(r chi.Router) {
		r.Use(s.requireClientAuth)
		s.HarnessPreparation.registerHarnessPreparation(r)
		r.Post("/llm/provider-probe", s.HarnessProviders.handleHarnessProviderProbe)
		r.Post("/llm/provider-tools", s.HarnessProviders.handleHarnessProviderTools)
		if s.manualLLM != nil {
			r.Get("/llm/pending", s.handleHarnessLLMPending)
			r.Post("/llm/respond", s.handleHarnessLLMRespond)
			r.Post("/llm/auto", s.handleHarnessLLMAuto)
		}
		r.Post("/overlays", s.HarnessPreparation.handleHarnessOverlays)
		r.Post("/upgrade-history", s.HarnessPreparation.handleHarnessUpgradeHistory)
		r.Post("/transcript", s.handleHarnessTranscript)
		r.Post("/preview", s.handleHarnessPreview)
		r.Post("/sessions/untrusted-content", s.handleHarnessUntrustedContent)
		r.Post("/checkpoints/tool_approval", s.handleHarnessToolApprovalCheckpoint)
		r.Post("/ask_user", s.handleHarnessAskUser)
		r.Get("/ask_user/last_response", s.handleHarnessAskUserLastResponse)
		r.Post("/visual_fixture", s.handleHarnessVisualFixture)
		r.Post("/review_loop_verdict", s.handleHarnessReviewLoopVerdict)
	})
}

// handleHarnessPreview publishes one preview event through project SSE.
func (s *HarnessControl) handleHarnessPreview(w http.ResponseWriter, r *http.Request) {
	var event wire.PreviewEvent
	if err := httpio.DecodeJSON(w, r, &event); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	event.SessionID = strings.TrimSpace(event.SessionID)
	event.PageID = strings.TrimSpace(event.PageID)
	if _, err := uuid.Parse(event.SessionID); err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "session_id must be a UUID")
		return
	}
	if event.PageID == "" || event.Op == "" {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "page_id and op are required")
		return
	}
	sess, ok := requestscope.Session(s.sessionStore, s.responses, w, r, event.SessionID)
	if !ok {
		return
	}
	s.eventPublisher.PublishPreview(r.Context(), sess.ProjectID, event.SessionID, event)
	httpio.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type harnessUntrustedContentReq struct {
	SessionID string `json:"session_id"`
}

// handleHarnessUntrustedContent records durable untrusted-content provenance.
func (s *HarnessControl) handleHarnessUntrustedContent(w http.ResponseWriter, r *http.Request) {
	var req harnessUntrustedContentReq
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if _, err := uuid.Parse(sessionID); err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "session_id must be a UUID")
		return
	}
	if err := s.harness.seeder.SeedUntrustedContent(r.Context(), sessionID); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": sessionID,
	})
}

type harnessTranscriptReq struct {
	SessionID string         `json:"session_id"`
	Messages  []wire.Message `json:"messages"`
}

// handleHarnessTranscript persists fixture rows through the real transcript and SSE path.
func (s *HarnessControl) handleHarnessTranscript(w http.ResponseWriter, r *http.Request) {
	var req harnessTranscriptReq
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if _, err := uuid.Parse(sessionID); err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "session_id must be a UUID")
		return
	}
	if len(req.Messages) == 0 || len(req.Messages) > 1_000 {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "messages must contain 1 to 1000 rows")
		return
	}
	if err := s.sessions.Runner.Transcript.AppendPlain(
		r.Context(),
		sessionID,
		s.stampActiveRun(r, sessionID, req.Messages)...,
	); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": sessionID,
		"count":      len(req.Messages),
	})
}

// stampActiveRun assigns seeded messages to the active workflow span.
func (s *HarnessControl) stampActiveRun(r *http.Request, sessionID string, msgs []wire.Message) []wire.Message {
	run, err := s.Workflow.Store.Runs.ActiveBySession(r.Context(), sessionID)
	if err != nil || run == nil {
		return msgs
	}
	for i := range msgs {
		if strings.TrimSpace(msgs[i].WorkflowRunID) == "" {
			msgs[i].WorkflowRunID = run.ID
		}
	}
	return msgs
}

type harnessAskUserReq struct {
	Secret       *workflowdef.SecretInputSpec `json:"secret,omitempty"`
	SessionID    string                       `json:"session_id"`
	Prompt       string                       `json:"prompt"`
	ResponseType string                       `json:"response_type"`
	Purpose      string                       `json:"purpose"`
	Options      []string                     `json:"options"`
	Artifacts    []string                     `json:"artifacts"`
}

func (s *HarnessControl) handleHarnessAskUser(w http.ResponseWriter, r *http.Request) {
	mgr := s.Workflow
	var req harnessAskUserReq
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "session_id is required")
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		prompt = "REST or GraphQL?"
	}
	// An omitted type lets the host choose it from the purpose and artifacts.
	rt := wire.FeedbackResponseType(strings.TrimSpace(req.ResponseType))
	artifacts := make([]string, 0, len(req.Artifacts))
	for _, a := range req.Artifacts {
		if id := strings.TrimSpace(a); id != "" {
			artifacts = append(artifacts, id)
		}
	}
	toolCallID := "harness-ask-" + uuid.NewString()
	assistantID := "harness-a-" + uuid.NewString()
	toolMsgID := "harness-tr-" + uuid.NewString()
	pendingBody := `{"status":"pending","phase_id":""}`
	args, err := harnessQuestionArgs(prompt, req, artifacts)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	written := harnessToolResultMessage(toolMsgID, assistantID, toolCallID, toolcontract.ToolCommand, pendingBody)
	written.ToolResult.TurnEffect = &wire.TurnEffect{Kind: wire.TurnEffectKindParks, Operation: "user_questions.insert"}
	msgs := []wire.Message{
		{
			ID:        assistantID,
			Role:      wire.MessageRoleAssistant,
			ToolCalls: []wire.ToolCall{{ID: toolCallID, Name: toolcontract.ToolCommand, Args: args}},
		},
		written,
	}
	if err := s.sessions.Runner.Transcript.AppendPlain(r.Context(), sessionID, s.stampActiveRun(r, sessionID, msgs)...); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	handle, err := mgr.Asks.RequestUserInput(r.Context(), sessionID, workflowinputs.UserInputRequest{
		Prompt:       prompt,
		ResponseType: rt,
		Secret:       req.Secret,
		Purpose:      req.Purpose,
		Options:      append([]string(nil), req.Options...),
		Artifacts:    artifacts,
		ToolCallID:   toolCallID,
	})
	if err != nil {
		reject := &workflowinputs.AskUserReject{}
		if errors.As(err, &reject) {
			s.responses.FailDetails(w, wire.ApiErrorCodeAskUserRejected, map[string]any{"reject_code": reject.Code.String()}, reject.Error())
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	// Announce the card after its transcript rows are durable.
	mgr.Asks.AnnouncePendingAsk(r.Context(), sessionID)
	// Publish the card to late SSE subscribers.
	if msgs, err := s.transcriptStore.GetMessages(r.Context(), sessionID); err == nil {
		for _, msg := range msgs {
			if wire.IsWorkflowFeedbackMessage(msg) && msg.WorkflowFeedback != nil && msg.WorkflowFeedback.PhaseID == handle.PhaseID {
				sess, _ := s.sessionStore.Get(r.Context(), sessionID)
				key := ""
				if sess != nil {
					key = sess.ProjectID
				}
				if key != "" {
					s.eventPublisher.PublishMessageAppend(r.Context(), key, sessionID, msg)
				}
				break
			}
		}
	}
	httpio.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"session_id":    sessionID,
		"phase_id":      handle.PhaseID,
		"tool_call_id":  toolCallID,
		"prompt":        handle.Prompt,
		"response_type": string(handle.ResponseType),
		"note":          "pending WorkflowFeedbackCard of the agent's question",
	})
}

// harnessQuestionArgs is the command that writes the seeded question as its row.
func harnessQuestionArgs(question string, req harnessAskUserReq, artifacts []string) (map[string]any, error) {
	row := map[string]any{"question": question}
	if responseType := strings.TrimSpace(req.ResponseType); responseType != "" {
		row["response_type"] = responseType
	}
	if purpose := strings.TrimSpace(req.Purpose); purpose != "" {
		row["purpose"] = purpose
	}
	for column, values := range map[string][]string{"options": req.Options, "artifacts": artifacts} {
		if len(values) > 0 {
			list := make([]any, 0, len(values))
			for _, value := range values {
				list = append(list, value)
			}
			row[column] = list
		}
	}
	if req.Secret != nil {
		row["secret"] = map[string]any{
			"name": req.Secret.Name, "variable": req.Secret.Variable, "purpose": req.Secret.Purpose, "scope": req.Secret.Scope,
		}
	}
	statement, _, ok := recordrelations.RowStatement(recordrelations.UserQuestions, row, nil)
	if !ok {
		return nil, fmt.Errorf("no statement writes this question")
	}
	return map[string]any{"command": "sqlite3 \"$db/records.db\" <<'SQL'\n" + statement + "\nSQL"}, nil
}

// harnessToolResultMessage keeps synthetic tool receipts attached to their durable call row.
func harnessToolResultMessage(id, assistantID, toolCallID, tool, content string) wire.Message {
	return wire.Message{
		ID:      id,
		Role:    wire.MessageRoleTool,
		Content: content,
		ToolResult: &wire.ToolResult{
			Tool:               tool,
			ToolCallID:         toolCallID,
			AssistantMessageID: assistantID,
			Content:            content,
		},
	}
}

type harnessReviewLoopVerdictReq struct {
	SessionID string            `json:"session_id"`
	Verdict   map[string]string `json:"verdict"`
}

// handleHarnessReviewLoopVerdict seeds a terminal review-loop verdict.
func (s *HarnessControl) handleHarnessReviewLoopVerdict(w http.ResponseWriter, r *http.Request) {
	mgr := s.Workflow
	var req harnessReviewLoopVerdictReq
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "session_id is required")
		return
	}
	if len(req.Verdict) == 0 {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "verdict is required")
		return
	}
	if _, err := mgr.Verdicts.RecordReviewLoopVerdict(r.Context(), sessionID, req.Verdict, nil, nil); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	run, err := mgr.Store.Runs.ActiveBySession(r.Context(), sessionID)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	phase := ""
	runID := ""
	if run != nil {
		phase = run.CurrentPhase
		runID = run.ID
	}
	httpio.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"session_id":    sessionID,
		"run_id":        runID,
		"current_phase": phase,
	})
}

// handleHarnessAskUserLastResponse distinguishes waiting answers from recorded decisions.
func (s *HarnessControl) handleHarnessAskUserLastResponse(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if sessionID == "" {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "session_id is required")
		return
	}
	msgs, err := s.transcriptStore.GetMessages(r.Context(), sessionID)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	recorded := len(msgs)
	if s.Workflow != nil && s.Workflow.Asks != nil {
		waiting, err := s.Workflow.Asks.UndeliveredAnswers(r.Context(), sessionID)
		if err != nil {
			s.responses.InternalError(w, r, err)
			return
		}
		msgs = append(msgs, waiting...)
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		msg := msgs[i]
		if msg.Kind != wire.MessageKindPersonDecision {
			continue
		}
		var body workflowinputs.AskUserAnswerBody
		if err := json.Unmarshal([]byte(msg.Content), &body); err != nil || body.Status != "answered" {
			continue
		}
		source := "person_decision"
		if i >= recorded {
			source = "waiting"
		}
		httpio.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"present":       true,
			"source":        source,
			"phase_id":      body.PhaseID,
			"response":      body.Response,
			"choices":       body.Choices,
			"response_type": body.ResponseType,
			"purpose":       body.Purpose,
			"resolved_by":   body.ResolvedBy,
		})
		return
	}
	httpio.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "present": false})
}

type harnessVisualFixtureReq struct {
	SessionID string `json:"session_id"`
	Caption   string `json:"caption"`
}

// handleHarnessVisualFixture seeds a 1×1 PNG into the session-tree visual store.
func (s *HarnessControl) handleHarnessVisualFixture(w http.ResponseWriter, r *http.Request) {
	var req harnessVisualFixtureReq
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "session_id is required")
		return
	}
	root, err := sessiontree.RootOf(r.Context(), s.sessionStore, sessionID)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	caption := strings.TrimSpace(req.Caption)
	if caption == "" {
		caption = "harness fixture"
	}
	art, err := s.visualStore.Put(r.Context(), root, visual.Entry{
		Meta: wire.VisualArtifact{
			Mime:    "image/png",
			Source:  wire.VisualArtifactSourceRender,
			Caption: caption,
		},
		Bytes: visual.TestPNG1x1Bytes(),
	})
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"artifact_id": art.ID,
		"session_id":  sessionID,
		"root_id":     root,
		"caption":     caption,
	})
}
