package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/socketref"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type harnessToolApprovalReq struct {
	FileChanges     []wire.ApprovalFileChange `json:"file_changes"`
	SessionID       string                    `json:"session_id"`
	Command         string                    `json:"command"`
	ConsequenceBand string                    `json:"consequence_band"`
	ConsequenceCode string                    `json:"consequence_code"`
	// ApprovedPath seeds an exact local socket card.
	ApprovedPath string `json:"approved_path"`
	ResolvedPath string `json:"resolved_path"`
	Title        string `json:"title"`
	// DirectIP seeds an unobserved network card.
	DirectIP             bool     `json:"direct_ip"`
	DeclaredDestinations []string `json:"declared_destinations"`
	// DeclaredHosts seeds a destination-set layout card.
	DeclaredHosts []string `json:"declared_hosts"`
	// Secret seeds an outbound secret-screen card.
	Secret *harnessSecretReq `json:"secret"`
	// PathSubjects seeds a unified path_access card via hitl.PathAccessPlan.
	PathSubjects []hitl.ApprovalPathSubject `json:"path_subjects"`
	// ReuseCeiling optionally caps durations for harness rendering (e.g. "none" to make "once" primary).
	ReuseCeiling string `json:"reuse_ceiling"`
}

// harnessSecretReq seeds one outbound secret card. Surface supplies the closed
// facts a real screen carries: receiver, rewritability, and redaction cost.
type harnessSecretReq struct {
	Recipients  []secretmatch.Recipient `json:"recipients"`
	Names       []string                `json:"names"`
	Surface     string                  `json:"surface"`
	Destination string                  `json:"destination"`
	RuleTitle   string                  `json:"rule_title"`
	Shape       string                  `json:"shape"`
	Managed     bool                    `json:"managed"`
	ProviderID  string                  `json:"provider_id"`
}

// handleHarnessToolApprovalCheckpoint seeds a pending approval card.
func (s *HarnessControl) handleHarnessToolApprovalCheckpoint(w http.ResponseWriter, r *http.Request) {
	var req harnessToolApprovalReq
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "session_id is required")
		return
	}
	command := strings.TrimSpace(req.Command)
	if command == "" {
		command = "git push origin main"
	}
	sess, ok := requestscope.Session(s.sessionStore, s.responses, w, r, sessionID)
	if !ok {
		return
	}
	if err := validateHarnessSecretReq(req.Secret); err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, err.Error())
		return
	}
	toolCallID := "harness-tc-" + uuid.NewString()
	assistantID := "harness-a-" + uuid.NewString()
	toolMsgID := "harness-tr-" + uuid.NewString()
	toolName, toolArgs := "command", map[string]any{"command": command}
	if len(req.FileChanges) > 0 {
		toolName = "write"
		toolArgs = map[string]any{"path": req.FileChanges[0].Path, "content": req.FileChanges[0].After}
	}
	msgs := []wire.Message{
		{
			ID:   assistantID,
			Role: wire.MessageRoleAssistant,
			ToolCalls: []wire.ToolCall{{
				ID:   toolCallID,
				Name: toolName,
				Args: toolArgs,
			}},
		},
	}
	// Resolution stamps its decision on the tool-result row. A socket card has
	// none, so it renders as an unmatched tail card.
	if strings.TrimSpace(req.ApprovedPath) == "" {
		msgs = append(msgs, harnessToolResultMessage(
			toolMsgID, assistantID, toolCallID, toolName, "awaiting approval",
		))
	}
	if err := s.sessions.Runner.Transcript.AppendPlain(r.Context(), sessionID, s.stampActiveRun(r, sessionID, msgs)...); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Harness tool approval"
	}
	band := wire.ConsequenceBand(strings.TrimSpace(req.ConsequenceBand))
	code := wire.ConsequenceCode(strings.TrimSpace(req.ConsequenceCode))
	_, decision := gate.Evaluate(harnessApprovalFacts(req), gate.DefaultPosture)
	cpReq := hitl.CheckpointRequest{
		SessionID:  sessionID,
		Kind:       wire.CheckpointKindToolApproval,
		Type:       hitl.DecisionTypeApprove,
		ToolCallID: toolCallID,
		ProjectID:  sess.ProjectID,
		Title:      title,
		Decision:   decision,
		ProposedAction: &hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: toolName,
				Args: toolArgs,
			},
			Presentation: hitl.ActionPresentation{
				Command: command,
			},
			Scope: hitl.ActionScope{
				SessionID:  sessionID,
				ProjectID:  sess.ProjectID,
				ProjectDir: "",
			},
		},
		ConsequenceBand: band,
		ConsequenceCode: code,
	}
	approved := strings.TrimSpace(req.ApprovedPath)
	resolved := strings.TrimSpace(req.ResolvedPath)
	ctx, socketScope := socketref.WithScope(r.Context())
	defer socketScope.Close()
	grant, err := harnessSocketGrant(ctx, approved, resolved)
	if err != nil {
		var refused *confine.SocketResolveError
		if errors.As(err, &refused) {
			s.responses.FailDetails(w, refused.Code, map[string]any{"field": "approved_path"}, refused.Error())
		} else {
			s.responses.InternalError(w, r, err)
		}
		return
	}
	applyHarnessSocketCapability(&cpReq, grant, band, code)
	applyHarnessDirectIPCapability(&cpReq, req, command, band, code)
	applyHarnessDeclaredEndpoints(&cpReq, req)
	if err := applyHarnessSecretScreen(&cpReq, req, band, code); err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, err.Error())
		return
	}
	applyHarnessFileChanges(&cpReq, req.FileChanges)
	if err := applyHarnessPathSubjects(&cpReq, req, command, band, code); err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, err.Error())
		return
	}
	dec, err := s.checkpoints.RequestCheckpoint(ctx, cpReq)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"checkpoint_id": dec.CheckpointID,
		"tool_call_id":  toolCallID,
		"session_id":    sessionID,
		"command":       command,
		"note":          fmt.Sprintf("pending tool_approval for %q", command),
	})
}

// harnessApprovalFacts gives a seeded card the gate that raises it in the product:
// a path card comes from a file outside the project, every other card from a request.
func harnessApprovalFacts(req harnessToolApprovalReq) gate.Facts {
	if len(req.PathSubjects) == 0 {
		return gate.Facts{
			Stage: gate.StagePreSpawn, Ran: gate.ProducerApprovalRequest,
			ApprovalRequest: &gate.ApprovalRequest{Count: 1},
		}
	}
	files := make([]gate.FileTarget, 0, len(req.PathSubjects))
	for _, subject := range req.PathSubjects {
		file := gate.FileTarget{Path: subject.Path, Mode: gate.ModeRead, OutsideRoots: true}
		if subject.Access == pathgrant.AccessWrite {
			file.Mode = gate.ModeWrite
		}
		files = append(files, file)
	}
	// A card names a write before the reads beside it.
	at := max(0, slices.IndexFunc(files, func(file gate.FileTarget) bool { return file.Mode == gate.ModeWrite }))
	file := files[at]
	file.Others = slices.Delete(files, at, at+1)
	return gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran: gate.ProducerContainment | gate.ProducerLease | gate.ProducerRule |
			gate.ProducerConsent | gate.ProducerFilePath | gate.ProducerDetection,
		File: &file,
	}
}

// applyHarnessPathSubjects seeds a unified path_access approval plan.
func applyHarnessPathSubjects(
	cpReq *hitl.CheckpointRequest,
	req harnessToolApprovalReq,
	command string,
	band wire.ConsequenceBand,
	code wire.ConsequenceCode,
) error {
	if cpReq == nil || len(req.PathSubjects) == 0 || cpReq.ProposedAction == nil {
		return nil
	}
	subjects := make([]pathgrant.Subject, 0, len(req.PathSubjects))
	for _, s := range req.PathSubjects {
		subjects = append(subjects, pathgrant.Subject{
			Requested: s.Requested,
			Path:      s.Path,
			Access:    s.Access,
			Folder:    s.Folder,
			Exact:     s.Exact,
			Create:    append([]string(nil), s.Create...),
		})
	}
	opts := []hitl.PathAccessPlanOption{
		hitl.WithPathDecision(cpReq.Decision),
		hitl.WithPathPresentation(cpReq.ProposedAction.Invocation.Tool, command, band, code, nil),
	}
	if strings.EqualFold(strings.TrimSpace(req.ReuseCeiling), "none") {
		opts = append(opts, hitl.WithPathReuseCeiling(gate.ScopeNone))
	}
	for _, subject := range subjects {
		opts = append(opts, hitl.WithPathCreations(subject.Path, harnessPathCreations(subject)))
	}
	plan, err := hitl.PathAccessPlan(subjects, *cpReq.ProposedAction, opts...)
	if err != nil {
		return err
	}
	cpReq.Title = plan.Subject.Title
	cpReq.ApprovalPlan = plan
	return nil
}

// harnessPathCreations describes creations under a folder that need not exist.
// The parent identity matches no real folder, so nothing can be created from it.
func harnessPathCreations(subject pathgrant.Subject) []hitl.ApprovedWriteRootCreation {
	creations := make([]hitl.ApprovedWriteRootCreation, 0, len(subject.Create))
	for i, entry := range subject.Create {
		creation := hitl.ApprovedWriteRootCreation{Path: entry, File: subject.CreationIsFile(entry)}
		if i == 0 {
			creation.ParentIdentity = "harness"
		}
		creations = append(creations, creation)
	}
	return creations
}

// applyHarnessDeclaredEndpoints seeds a provider destination set.
func applyHarnessDeclaredEndpoints(cpReq *hitl.CheckpointRequest, req harnessToolApprovalReq) {
	if cpReq == nil || cpReq.ProposedAction == nil || len(req.DeclaredHosts) == 0 {
		return
	}
	action := cpReq.ProposedAction
	action.Invocation.Tool = hitl.NetworkEgressTool
	declared, args := hitl.BindDeclaredEndpoints(req.DeclaredHosts, &action.Execution.Contained)
	action.Invocation.Args = args
	count := declared.HostCount
	noun := "endpoints"
	if count == 1 {
		noun = "endpoint"
	}
	countedNoun := strconv.Itoa(count) + " configured " + noun
	if strings.TrimSpace(req.Title) == "" {
		cpReq.Title = "Allow network: " + countedNoun
	}
	cpReq.Explanation = &hitl.ApprovalExplanation{
		What: "Connect to the " + countedNoun + " this tool call reaches",
		Who:  "a search the agent is running, in a chat that has read external content",
		IfWrong: "This chat has read content from outside it. These destinations come from your " +
			"provider catalog rather than from that content, but the text sent to them does not — " +
			"so this is where a planted instruction could carry data out inside a query.",
		AllowLine: "connections to these " + countedNoun,
	}
	cpReq.Payload = declared
}

func applyHarnessDirectIPCapability(
	cpReq *hitl.CheckpointRequest,
	req harnessToolApprovalReq,
	command string,
	band wire.ConsequenceBand,
	code wire.ConsequenceCode,
) {
	if !req.DirectIP || cpReq == nil {
		return
	}
	if band == "" {
		cpReq.ConsequenceBand = wire.ConsequenceBandHighRisk
	}
	if code == "" {
		cpReq.ConsequenceCode = wire.ConsequenceCodeDirectIp
	}
	if strings.TrimSpace(req.Title) == "" {
		cpReq.Title = "Run with direct network access"
	}
	cpReq.Explanation = &hitl.ApprovalExplanation{
		What:      hitl.DirectIPWhat,
		Who:       hitl.WhoAgentCommand,
		IfWrong:   hitl.DirectIPIfWrong,
		AllowLine: hitl.DirectIPAllowLine,
	}
	cpReq.GrantOffers = capabilitygrants.DirectIPExecutionGrantOffers(
		hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "command",
			},
			Scope: cpReq.ProposedAction.Scope,
			Presentation: hitl.ActionPresentation{
				Command: command,
			},
		},
		hitl.DirectIPLease{
			ActionDigest:         "harness-direct-ip",
			RequestDigest:        "harness-direct-ip-request",
			ConfinementDigest:    "harness-direct-ip-confinement",
			DeclaredDestinations: append([]string(nil), req.DeclaredDestinations...),
			CommandSummary:       command,
		},
	)
	cpReq.Payload = &hitl.DirectIPCapability{
		Visibility:           hitl.DirectIPVisibilityUnobserved,
		AFUnix:               hitl.DirectIPAFUnixExactGrantsOnly,
		DeclaredDestinations: append([]string(nil), req.DeclaredDestinations...),
		ActionDigest:         "harness-direct-ip",
		CommandSummary:       command,
	}
}

func validateHarnessSecretReq(secret *harnessSecretReq) error {
	if secret == nil {
		return nil
	}
	if raw := strings.TrimSpace(secret.Surface); raw != "" {
		if _, ok := secretmatch.ParseScreenSurface(raw); !ok {
			return fmt.Errorf("secret.surface %q is not a declared screen surface", raw)
		}
	}
	for i, recipient := range secret.Recipients {
		if _, ok := secretmatch.ParseScreenSurface(string(recipient.Surface)); !ok {
			return fmt.Errorf("secret.recipients[%d].surface %q is not a declared screen surface", i, recipient.Surface)
		}
		if !recipient.Surface.AcceptsDestination(recipient.Kind) {
			return fmt.Errorf("secret.recipients[%d].kind %q does not match surface %q", i, recipient.Kind, recipient.Surface)
		}
	}
	return nil
}

// applyHarnessSecretScreen seeds an outbound secret card through the payload
// the live screen builds, so the harness exercises the real plan compiler.
func applyHarnessSecretScreen(
	cpReq *hitl.CheckpointRequest,
	req harnessToolApprovalReq,
	band wire.ConsequenceBand,
	code wire.ConsequenceCode,
) error {
	if req.Secret == nil || cpReq == nil {
		return nil
	}
	if err := validateHarnessSecretReq(req.Secret); err != nil {
		return err
	}
	surface := secretmatch.SurfaceModel
	if raw := strings.TrimSpace(req.Secret.Surface); raw != "" {
		surface, _ = secretmatch.ParseScreenSurface(raw)
	}
	ruleID := strings.TrimSpace(req.Secret.RuleTitle)
	if req.Secret.Managed {
		ruleID = secretmatch.ManagedRuleID
	}
	if band == "" {
		cpReq.ConsequenceBand = wire.ConsequenceBandHighRisk
	}
	if code == "" {
		cpReq.ConsequenceCode = wire.ConsequenceCodeSecret
	}
	label := surface.Label()
	title := fmt.Sprintf("Credential detected before sending this %s", label)
	if req.Secret.Managed {
		title = fmt.Sprintf("A protected value will be used in this %s", label)
	}
	if strings.TrimSpace(req.Title) == "" {
		cpReq.Title = title
	}
	destination := strings.TrimSpace(req.Secret.Destination)
	screen := &hitl.SecretScreen{
		Surface: string(surface), SurfaceLabel: label,
		CanRedact: surface.CanRedact(), CanTrack: surface == secretmatch.SurfaceModel,
		RedactionNote:    surface.RedactionNote(),
		RedactionBreaks:  surface.RedactionBreaksRequest(),
		Managed:          req.Secret.Managed,
		DestinationID:    destination,
		DestinationLabel: destination,
		Recipients:       req.Secret.Recipients, SecretNames: req.Secret.Names,
		DestinationKind: surface.DestinationKind(),
		ProviderID:      strings.TrimSpace(req.Secret.ProviderID),
		RuleID:          ruleID,
		RuleTitle:       firstNonEmpty(req.Secret.RuleTitle, secretmatch.ManagedRuleTitle),
		GenericShape:    firstNonEmpty(req.Secret.Shape, "a1b2 (4 characters)"),
		Occurrences:     1,
		SourceKind:      string(secretmatch.SourceToolArgument),
		SourcePath:      "body",
		OriginKind:      secretmatch.OriginField,
		ToolCallID:      cpReq.ToolCallID,
	}
	cpReq.Payload = screen
	if req.Secret.Managed && len(req.Secret.Recipients) > 0 {
		grant := hitl.ApprovalGrant{
			ID: "grant_harness_secret_" + cpReq.ToolCallID, Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: cpReq.SessionID, ProjectID: cpReq.ProjectID,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySecret, Pattern: secretmatch.FingerprintDigest([]secretmatch.SecretFingerprint{"harness-value"})},
			Title:     hitl.TitleSendForThisChat, Coverage: "Protected values with the shown recipients", ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "a value or recipient changes",
			SecretFingerprints: []string{"harness-value"}, SecretRecipients: req.Secret.Recipients, SecretNames: req.Secret.Names, Witness: hitl.SecretReleaseWitness(req.Secret.Recipients),
		}
		cpReq.GrantOffers = []hitl.ApprovalGrantOffer{{ID: grant.ID, Rung: hitl.ApprovalRungChat, Scope: grant.Scope, Title: grant.Title, Coverage: grant.Coverage, ExpiresWhen: grant.ExpiresWhen, ReaskWhen: grant.ReaskWhen, Grant: grant}}
	}
	// Matches the live screen's copy when the approval catalog has no entry.
	cpReq.Explanation = &hitl.ApprovalExplanation{
		What:      hitl.SecretImpact(screen),
		Who:       "An external destination would receive this content if you allow this request.",
		IfWrong:   "Denying only blocks this request; the secret stays on your machine.",
		AllowLine: "sending this outbound request despite the match",
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// handleHarnessAskUser seeds a pending coordinator question.
