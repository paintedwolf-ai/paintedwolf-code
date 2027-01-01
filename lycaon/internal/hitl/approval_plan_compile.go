package hitl

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

var errUndeclaredApprovalPayload = errors.New("undeclared approval payload")

// CompileCheckpointApprovalPlan composes every contribution already resolved
// for a checkpoint into the single plan persisted, rendered and applied.
func CompileCheckpointApprovalPlan(req CheckpointRequest) (*ApprovalPlan, error) {
	screen, isSecret := req.Payload.(*SecretScreen)
	if isSecret {
		if err := screen.validateDestinations(); err != nil {
			return nil, err
		}
	}
	if req.ApprovalPlan != nil {
		return req.ApprovalPlan, nil
	}
	if req.ProposedAction == nil {
		return nil, fmt.Errorf("proposed action required")
	}
	if req.Decision == nil {
		return nil, fmt.Errorf("gate decision required")
	}
	action := *req.ProposedAction
	displayAction, err := redactedApprovalAction(action)
	if err != nil {
		return nil, err
	}
	fileChanges := displayAction.Mutations.FileChanges
	if action.Invocation.NativeInputs == nil {
		fileChanges = redactedFileChanges(fileChanges)
	}
	text, err := checkpointPresentationText(req)
	if err != nil {
		return nil, err
	}
	subjects, err := filesystemPathSubjects(action, req)
	if err != nil {
		return nil, err
	}
	if len(subjects) > 0 {
		return compiledPathAccessPlan(subjects, action, displayAction, req, text.rules)
	}

	title := text.title
	stage := ApprovalStagePreSpawn
	var subject ApprovalSubject
	declared := PayloadAs[*DeclaredEndpoints](req.Payload)
	if declared == nil {
		subject, err = genericApprovalSubject(displayAction, title)
	} else {
		if hasSpecializedExecutionSubject(action, req) || opensSandbox(action) {
			return nil, fmt.Errorf("declared destinations cannot be combined with another approval subject")
		}
		subject, err = declared.approvalSubject(title, action)
		stage = ApprovalStagePreDial
	}
	if err != nil {
		return nil, err
	}
	primaryGate, cited, reasons := PresentDecision(req.Decision)
	presentation := ApprovalPresentation{
		FileChanges: fileChanges,
		Action:      actionLabel(displayAction), Tool: presentedTool(displayAction), Command: displayAction.Presentation.Command,
		Impact: firstNonEmpty(displayAction.Presentation.EstimatedImpact, "Allow the agent to perform this exact action."),
		Lead:   leadFact(primaryGate, cited),
		Gate:   primaryGate, Cited: cited, GrantDelta: req.GrantDelta,
		ConsequenceBand: string(req.ConsequenceBand), ConsequenceCode: string(req.ConsequenceCode),
		Detection:     req.Detection,
		ApprovalRules: text.rules,
	}
	if req.Explanation != nil {
		presentation.Impact = text.explanation.What
		presentation.Who = text.explanation.Who
		presentation.IfWrong = text.explanation.IfWrong
		presentation.AllowLine = text.explanation.AllowLine
	}
	// The sentence of the gate that asks does not replace the row's own.
	if row := displayAction.Invocation.Row; row != nil {
		presentation.IfWrong = joinCapabilityCopy(row.IfWrong, presentation.IfWrong)
	}

	options := coverFurtherStages(approvalOptionsFromOffers(req.GrantOffers, true), displayAction.Presentation.FurtherStages)
	asksExecution := asksExecutionBoundary(action, req)
	switch {
	case action.Execution.PackageExecution != nil:
		if subject, err = packageExecutionSubject(displayAction, title); err != nil {
			return nil, err
		}
	case req.Payload != nil:
		switch payload := req.Payload.(type) {
		case *SocketCapability:
			subject = socketApprovalSubject(title, payload.Targets)
			options = socketApprovalOptions(req, payload, action)
		case *DirectIPCapability:
			subject = directIPApprovalSubject(title, payload)
			directIPOptions, err := directIPApprovalOptions(req, payload)
			if err != nil {
				return nil, err
			}
			options = directIPOptions
		case *DeclaredEndpoints:
			// Subject and stage are already set above after validation.
		case *SecretScreen:
			stage = ApprovalStagePreSend
			subject = secretApprovalSubject(title, payload)
			options = attachSecretServiceConnections(action, payload, secretApprovalOptions(payload, req.GrantOffers))
			presentSecretScreen(&presentation, payload)
		default:
			return nil, fmt.Errorf("%w: %T", errUndeclaredApprovalPayload, payload)
		}
	case asksExecution && action.Execution.Contained.HostExecution:
		subject = ApprovalSubject{
			Kind:    ApprovalSubjectHostExecution,
			Title:   firstNonEmpty(title, HostExecutionTitle),
			Targets: []ApprovalTarget{{Kind: api.ApprovalTargetKindHostExecution, Label: action.Presentation.Command}},
		}
		presentation.Impact = HostExecutionWhat
		presentation.IfWrong = HostExecutionIfWrong
		presentation.AllowLine = ExecutionAllowLine
	case asksExecution && action.Execution.Contained.ProcessControl:
		subject = ApprovalSubject{
			Kind:    ApprovalSubjectProcessControl,
			Title:   firstNonEmpty(title, ProcessControlTitle),
			Targets: []ApprovalTarget{{Kind: api.ApprovalTargetKindProcessControl, Label: action.Presentation.Command}},
		}
		presentation.Impact = ProcessControlWhat
		presentation.IfWrong = ProcessControlIfWrong
		presentation.AllowLine = ExecutionAllowLine
	case asksExecution && action.Execution.Contained.CredentialStore:
		subject = ApprovalSubject{
			Kind:    ApprovalSubjectCredentialStore,
			Title:   firstNonEmpty(title, CredentialStoreTitle),
			Targets: []ApprovalTarget{{Kind: api.ApprovalTargetKindCredentialStore, Label: action.Presentation.Command}},
		}
		presentation.Impact = CredentialStoreWhat
		presentation.IfWrong = CredentialStoreIfWrong
		presentation.AllowLine = ExecutionAllowLine
	}

	options = append(options, checkpointQuietOptions(action, req)...)
	if screen != nil && len(screen.Recipients) > 1 {
		for i := range options {
			if options[i].Kind == ApprovalOptionQuiet {
				options[i].Disabled = true
				options[i].Note = "Choose a duration that covers the protected values and every named recipient."
			}
		}
	}

	if len(options) == 0 {
		return nil, fmt.Errorf("approval plan has no valid affirmative option")
	}
	face := FaceContext{}
	if screen != nil {
		face.SecretManaged = screen.Managed
	}
	plan, err := NewApprovalPlan(action, stage, subject, presentation, reasons, options, face)
	if err != nil || screen == nil {
		return plan, err
	}
	return plan.WithHeld(screen.Held)
}

// presentSecretScreen renders the reviewed surface, redaction note and
// location of an outbound secret card.
func presentSecretScreen(presentation *ApprovalPresentation, screen *SecretScreen) {
	presentation.IgnoreCandidateID = screen.IgnoreCandidateID
	if label := strings.TrimSpace(screen.SurfaceLabel); label != "" {
		presentation.Action = "Send " + label
		presentation.Tool = label
	}
	if !screen.CanRedact {
		presentation.OptionNote = strings.TrimSpace(screen.RedactionNote)
		// The note also names a held grant that could not answer.
		if screen.StandingRedactionHeld {
			presentation.OptionNote = strings.TrimSpace(
				presentation.OptionNote + " " + NoteStandingRedactionHeld,
			)
		}
	}
	if screen.Contested {
		presentation.OptionNote = strings.TrimSpace(
			NoteContestedRedaction + " " + presentation.OptionNote,
		)
	}
	if cmd := strings.TrimSpace(screen.CommandLine); cmd != "" {
		presentation.Command = cmd
	}
	presentation.Location = compileSecretLocation(screen)
}

func hasSpecializedExecutionSubject(action ProposedAction, req CheckpointRequest) bool {
	return PayloadAs[*SecretScreen](req.Payload) != nil || PayloadAs[*SocketCapability](req.Payload) != nil || PayloadAs[*DirectIPCapability](req.Payload) != nil ||
		action.Execution.PackageExecution != nil || asksExecutionBoundary(action, req)
}

func opensSandbox(action ProposedAction) bool {
	contained := action.Execution.Contained
	return contained.HostExecution || contained.ProcessControl || contained.CredentialStore
}

// asksExecutionBoundary reports whether the card asks to open the sandbox. A
// call that was already allowed to can still ask about a file it changes.
func asksExecutionBoundary(action ProposedAction, req CheckpointRequest) bool {
	return req.Decision.IsExecutionBoundary() && opensSandbox(action)
}

// filesystemPathSubjects returns the path subjects of a checkpoint that asks
// only about files, so it is presented as one path access card.
func filesystemPathSubjects(action ProposedAction, req CheckpointRequest) ([]pathgrant.Subject, error) {
	if PayloadAs[*DeclaredEndpoints](req.Payload) != nil || hasSpecializedExecutionSubject(action, req) || !gate.IsFilesystem(req.Decision.Primary) {
		return nil, nil
	}
	if req.Decision.File != nil {
		subjects, err := SelectedFileSubjects(action, *req.Decision.File)
		if err != nil || len(subjects) > 0 {
			return subjects, err
		}
	}
	for _, offer := range req.GrantOffers {
		if offer.Grant.Predicate.Path != nil {
			return nil, errors.New("file grant requires an absolute reviewed path")
		}
	}
	return nil, nil
}

func compiledPathAccessPlan(subjects []pathgrant.Subject, action, displayAction ProposedAction, req CheckpointRequest, rules []ApprovalRuleMatch) (*ApprovalPlan, error) {
	var programRead *OptionCopy
	if req.Explanation != nil {
		programRead = req.Explanation.ProgramRead
	}
	return PathAccessPlan(
		subjects,
		action,
		WithPathDecision(req.Decision),
		WithPathPresentation(
			presentedTool(displayAction),
			displayAction.Presentation.Command,
			req.ConsequenceBand,
			req.ConsequenceCode,
			rules,
		),
		WithPathProgramRead(programRead),
		withPathRow(displayAction.Invocation.Row),
		WithPathQuietOptions(checkpointQuietOptions(action, req)),
	)
}

// leadFact lifts the primary gate's most distinguishing citation onto the face.
func leadFact(primary api.ApprovalGate, cited []PresentedFact) string {
	for _, key := range gate.LeadFactKeys() {
		for _, fact := range cited {
			if fact.Gate == primary && fact.Key == key && strings.TrimSpace(fact.Value) != "" {
				return sentenceCase(fact.Value)
			}
		}
	}
	return ""
}

func sentenceCase(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[size:]
}

func redactedApprovalAction(action ProposedAction) (ProposedAction, error) {
	if action.Invocation.NativeInputs != nil {
		return action.Invocation.NativeInputs.inspectAction(action)
	}
	action.Invocation.Tool = observability.RedactCaptureText(action.Invocation.Tool)
	if action.Invocation.Row != nil {
		row := *action.Invocation.Row
		row.Text = observability.RedactCaptureText(row.Text)
		row.Files = slices.Clone(row.Files)
		for i := range row.Files {
			row.Files[i].Path = observability.RedactCaptureText(row.Files[i].Path)
		}
		action.Invocation.Row = &row
	}
	action.Presentation.PresentationTool = observability.RedactCaptureText(action.Presentation.PresentationTool)
	action.Presentation.Command = observability.RedactCaptureText(action.Presentation.Command)
	action.Presentation.EstimatedImpact = observability.RedactCaptureText(action.Presentation.EstimatedImpact)
	action.Presentation.FurtherStages = observability.RedactCaptureText(action.Presentation.FurtherStages)
	action.Scope.ProjectDir = observability.RedactCaptureText(action.Scope.ProjectDir)
	action.Invocation.Files = append([]string(nil), action.Invocation.Files...)
	for i := range action.Invocation.Files {
		action.Invocation.Files[i] = observability.RedactCaptureText(action.Invocation.Files[i])
	}
	action.Egress.DeclaredDestinations = append([]string(nil), action.Egress.DeclaredDestinations...)
	for i := range action.Egress.DeclaredDestinations {
		action.Egress.DeclaredDestinations[i] = observability.RedactCaptureText(action.Egress.DeclaredDestinations[i])
	}
	if scrubbed, ok := observability.RedactCaptureValue(action.Invocation.Args).(map[string]any); ok {
		action.Invocation.Args = scrubbed
	}
	return action, nil
}

// redactedFileChanges screens the text and paths a person reads. Sizes and
// hashes stay exact, so the review still names the bytes the digest bound.
func redactedFileChanges(changes []api.ApprovalFileChange) []api.ApprovalFileChange {
	if len(changes) == 0 {
		return nil
	}
	out := make([]api.ApprovalFileChange, len(changes))
	for i, change := range changes {
		change.Path = observability.RedactCaptureText(change.Path)
		change.FromPath = observability.RedactCaptureText(change.FromPath)
		change.Before = observability.RedactCaptureText(change.Before)
		change.After = observability.RedactCaptureText(change.After)
		out[i] = change
	}
	return out
}

func packageExecutionSubject(action ProposedAction, title string) (ApprovalSubject, error) {
	execution := action.Execution.PackageExecution
	if execution == nil {
		return genericApprovalSubject(action, title)
	}
	targets := make([]ApprovalTarget, 0, len(execution.Packages))
	boundary := confine.NewRemotePackageExecutionBoundary(execution.AllowedHosts, execution.ApprovedReadPaths)
	for _, pkg := range execution.Packages {
		version := strings.TrimSpace(pkg.ResolvedVersion)
		if version == "" {
			version = strings.TrimSpace(pkg.RequestedVersion)
		}
		label := strings.TrimSpace(pkg.Name)
		if version != "" {
			label += "@" + version
		}
		details := map[string]any{
			"system": pkg.System, "manager": execution.Manager,
			"operation":                   execution.Operation,
			"ambient_credentials_removed": boundary.AmbientCredentialsRemoved,
			"protected_reads_denied":      boundary.ProtectedReadsDenied,
			"approved_read_paths":         boundary.ApprovedReadPaths,
			"network_scope":               boundary.NetworkScope,
		}
		if len(boundary.AllowedHosts) > 0 {
			details["allowed_hosts"] = append([]string(nil), boundary.AllowedHosts...)
		}
		if pkg.RequestedVersion != "" {
			details["requested_version"] = pkg.RequestedVersion
		}
		if pkg.ResolvedVersion != "" {
			details["resolved_version"] = pkg.ResolvedVersion
		}
		if pkg.PublishedAt != nil {
			details["published_at"] = pkg.PublishedAt.Format(time.RFC3339)
		}
		if pkg.AgeDays != nil {
			details["age_days"] = *pkg.AgeDays
		}
		if pkg.Registry != "" {
			details["registry"] = pkg.Registry
		}
		if pkg.SourceRepository != "" {
			details["source_repository"] = pkg.SourceRepository
		}
		if pkg.VerifiedAttestation {
			details["verified_attestation"] = true
		}
		if pkg.StatusDetail != "" {
			details["identity_detail"] = pkg.StatusDetail
		}
		targets = append(targets, ApprovalTarget{Kind: api.ApprovalTargetKindPackage, Label: label, IdentityStatus: pkg.Status, Details: details})
	}
	return ApprovalSubject{
		Kind:    ApprovalSubjectPackageSet,
		Title:   firstNonEmpty(title, "Run downloaded package code"),
		Summary: "The exact package identity and the downloaded-code boundary are shown before this action runs.",
		Targets: targets,
	}, nil
}

func socketApprovalOptions(req CheckpointRequest, socket *SocketCapability, action ProposedAction) []ApprovalOption {
	targets := make([]ApprovalSocketTarget, 0, len(socket.Targets))
	for _, target := range socket.Targets {
		targets = append(targets, ApprovalSocketTarget{
			ApprovedPath: target.ApprovedPath,
			ResolvedPath: target.ResolvedPath, Binding: target.Binding,
		})
	}
	permit := SocketOnceGrantDelta(action.ChatSession(), EffectPermitIdentity{SessionID: req.SessionID, ToolCallID: req.ToolCallID}, GrantKey(action).String(), targets)
	once := ApprovalOption{
		ID: "approve_socket_set_once", Kind: ApprovalOptionCurrentAction, Rung: ApprovalRungOnce,
		Title: TitleAllowOnce, Coverage: "only these local services for this action",
		ExpiresWhen: ExpiresAfterThisAction, ReaskWhen: "a later action requests these services",
		DecisionAction: ApprovalOptionApprove, Authority: []ApprovalAuthorityDelta{permit},
	}
	options := []ApprovalOption{once}
	for _, offer := range req.GrantOffers {
		options = append(options, ContinuingLeaseOption(offer, permit))
	}
	return options
}

func directIPApprovalOptions(req CheckpointRequest, direct *DirectIPCapability) ([]ApprovalOption, error) {
	var lease *DirectIPLease
	for _, offer := range req.GrantOffers {
		for _, authority := range offer.Authority {
			if authority.Grant != nil && authority.Grant.Predicate.DirectIP != nil && authority.Grant.Predicate.DirectIP.Lease.Complete() {
				cp := authority.Grant.Predicate.DirectIP.Lease
				lease = &cp
				break
			}
		}
		if lease != nil {
			break
		}
	}
	if lease == nil {
		return nil, fmt.Errorf("direct-IP approval requires a complete host lease")
	}
	if direct != nil && direct.ActionDigest != "" {
		lease.ActionDigest = direct.ActionDigest
	}
	permit := DirectIPOnceGrantDelta(EffectPermitIdentity{SessionID: req.SessionID, ToolCallID: req.ToolCallID}, *lease)
	once := ApprovalOption{
		ID: "approve_direct_ip_once", Kind: ApprovalOptionCurrentAction, Rung: ApprovalRungOnce,
		Title: TitleAllowOnce, Coverage: "only this exact direct-network action",
		ExpiresWhen: ExpiresAfterThisAction, ReaskWhen: ReaskWhenActionRunsAgain,
		DecisionAction: ApprovalOptionApprove, Authority: []ApprovalAuthorityDelta{permit},
	}
	options := []ApprovalOption{once}
	for _, offer := range req.GrantOffers {
		options = append(options, ContinuingLeaseOption(offer, permit))
	}
	return options, nil
}

func approvalOptionsFromOffers(offers []ApprovalGrantOffer, includeCurrent bool) []ApprovalOption {
	options := make([]ApprovalOption, 0, len(offers)+1)
	if includeCurrent {
		options = append(options, CurrentActionOption())
	}
	for _, offer := range offers {
		options = append(options, GrantOption(offer))
	}
	return options
}

// coverFurtherStages states on each choice about the exact action that it also
// covers the program's further stages in this command.
func coverFurtherStages(options []ApprovalOption, program string) []ApprovalOption {
	if program == "" {
		return options
	}
	for i := range options {
		switch option := &options[i]; {
		case option.Kind == ApprovalOptionCurrentAction:
			option.Coverage = CoverageFurtherStages(program)
			option.ExpiresWhen, option.ReaskWhen = ExpiresWhenCommandEnds, ReaskWhenAnotherCommandRunsIt
		case option.Coverage == CoverageOnlyExactActionArgs:
			option.Coverage += "; in this command, " + CoverageFurtherStages(program)
		}
	}
	return options
}

// secretRedactedOption is the redacted send this surface allows. Contested
// cards keep it disabled, in place.
func secretRedactedOption(secret *SecretScreen) ApprovalOption {
	switch {
	case secret.CanRedact && !secret.Contested && secret.RedactionBreaks:
		return BreakingSendRedactedOption()
	case secret.CanRedact && !secret.Contested:
		return SendRedactedOption()
	case secret.Contested:
		return UnavailableSendRedactedOption(NoteContestedRedaction)
	}
	return UnavailableSendRedactedOption(strings.TrimSpace(secret.RedactionNote))
}

func secretApprovalOptions(secret *SecretScreen, offers []ApprovalGrantOffer) []ApprovalOption {
	options := make([]ApprovalOption, 0, len(offers)+2)
	if secret.CanTrack && !secret.Contested {
		options = append(options, TrackAndReplaceOption())
	}
	options = append(options, secretRedactedOption(secret), secretSendOption(secret.Managed))
	for _, offer := range offers {
		options = append(options, GrantOption(offer))
	}
	return options
}

func genericApprovalSubject(action ProposedAction, title string) (ApprovalSubject, error) {
	if action.Invocation.Tool == "network" {
		host, _ := action.Invocation.Args["host"].(string)
		host = strings.TrimSpace(host)
		if host == "" {
			return ApprovalSubject{}, fmt.Errorf("network approval plan requires destination host")
		}
		return ApprovalSubject{
			Kind:    ApprovalSubjectAction,
			Title:   firstNonEmpty(title, "Allow network: "+host),
			Targets: []ApprovalTarget{{Kind: api.ApprovalTargetKindDestination, Label: host, Details: map[string]any{"tool": action.Invocation.Tool, "args": action.Invocation.Args}}},
		}, nil
	}
	if row := action.Invocation.Row; row != nil {
		return ApprovalSubject{
			Kind: ApprovalSubjectAction, Title: row.Title,
			Targets: []ApprovalTarget{row.target()},
		}, nil
	}
	label := strings.TrimSpace(action.Presentation.Command)
	if label == "" {
		if len(action.Invocation.Files) > 0 {
			label = strings.Join(action.Invocation.Files, "\n")
		} else if encoded, err := json.Marshal(action.Invocation.Args); err == nil && string(encoded) != "{}" {
			label = string(encoded)
		}
	}
	if label == "" {
		label = action.Invocation.Tool
	}
	return ApprovalSubject{
		Kind: ApprovalSubjectAction, Title: firstNonEmpty(title, "Approve "+action.Invocation.Tool),
		Targets: []ApprovalTarget{{Kind: api.ApprovalTargetKindAction, Label: label, Details: map[string]any{"tool": action.Invocation.Tool, "args": action.Invocation.Args}}},
	}, nil
}

func socketApprovalSubject(title string, sockets []SocketCapabilityTarget) ApprovalSubject {
	targets := make([]ApprovalTarget, 0, len(sockets))
	for _, socket := range sockets {
		// Subject paths are display; the authority deltas keep the exact bytes.
		targets = append(targets, ApprovalTarget{Kind: api.ApprovalTargetKindSocket, Label: reviewDisplayText(socket.ApprovedPath), Details: map[string]any{
			"approved_path": reviewDisplayText(socket.ApprovedPath), "resolved_path": reviewDisplayText(socket.ResolvedPath),
			"already_chat_granted": socket.AlreadyChatGranted,
		}})
	}
	return ApprovalSubject{Kind: ApprovalSubjectSocketSet, Title: firstNonEmpty(title, "Allow local services"), Targets: targets}
}

func directIPApprovalSubject(title string, direct *DirectIPCapability) ApprovalSubject {
	label := strings.TrimSpace(observability.RedactCaptureText(direct.CommandSummary))
	if label == "" {
		label = "Direct outbound networking"
	}
	return ApprovalSubject{Kind: ApprovalSubjectDirectIP, Title: firstNonEmpty(title, "Allow direct network access"), Targets: []ApprovalTarget{{
		Kind: api.ApprovalTargetKindDirectIP, Label: label, Details: map[string]any{
			"visibility": direct.Visibility, "af_unix": direct.AFUnix,
			"declared_destinations": direct.DeclaredDestinations,
		},
	}}}
}

func secretApprovalSubject(title string, secret *SecretScreen) ApprovalSubject {
	details := map[string]any{}
	if shape := strings.TrimSpace(secret.GenericShape); shape != "" {
		details[secretGenericShapeDetail] = shape
	}
	if secret.ScreeningGap != "" {
		details[secretScreeningGapDetail] = string(secret.ScreeningGap)
	}
	if secret.Occurrences > 1 {
		details["occurrences"] = secret.Occurrences
	}
	return ApprovalSubject{Kind: ApprovalSubjectSecret, Title: firstNonEmpty(title, "Review detected credential"), Targets: []ApprovalTarget{{
		Kind: api.ApprovalTargetKindSecret, Label: secretEvidenceLabel(secret), Details: details,
	}}}
}

// secretEvidenceLabel combines shape and variable provenance.
func secretEvidenceLabel(secret *SecretScreen) string {
	rule := strings.TrimSpace(secret.RuleTitle)
	name := strings.TrimSpace(secret.VarName)
	container := strings.TrimSpace(secret.Container)
	if name == "" || container == "" {
		return rule
	}
	provenance := "the value of " + name + " from " + container
	if rule == "" || secret.RuleID == secretmatch.HarvestRuleID {
		return provenance
	}
	return rule + " · " + provenance
}

func actionLabel(action ProposedAction) string {
	if strings.TrimSpace(action.Presentation.Command) != "" {
		return "Run command"
	}
	if action.Invocation.Row != nil {
		return action.Invocation.Row.Title
	}
	if action.Invocation.Tool == "" {
		return "Run action"
	}
	return "Use " + action.Invocation.Tool
}

// presentedTool is what a card calls the action's tool. A row has its title.
func presentedTool(action ProposedAction) string {
	if action.Invocation.Row != nil {
		return action.Invocation.Row.Title
	}
	return firstNonEmpty(action.Presentation.PresentationTool, action.Invocation.Tool)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
