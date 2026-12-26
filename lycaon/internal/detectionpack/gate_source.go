package detectionpack

import (
	"crypto/sha256"
	"encoding/base64"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// GateSource adapts detection matching to the approval gate.
type GateSource struct {
	m         *Matcher
	semantics *ActionSemanticsCatalog
}

// NewGateSource wraps m. A nil matcher yields a source that never matches.
func NewGateSource(m *Matcher, semantics ...*ActionSemanticsCatalog) *GateSource {
	source := &GateSource{m: m}
	if len(semantics) > 0 {
		source.semantics = semantics[0]
	}
	return source
}

// MatchAction returns the most severe match for the posture.
func (s *GateSource) MatchAction(action hitl.ProposedAction, posture gate.Posture) (hitl.DetectionMatch, bool) {
	hits := s.ActionMatches(action, posture)
	if len(hits) == 0 {
		return hitl.DetectionMatch{}, false
	}
	return hits[0].DetectionMatch, true
}

// ActionMatches returns every match that asks at the posture, most severe first.
func (s *GateSource) ActionMatches(action hitl.ProposedAction, posture gate.Posture) []hitl.ActionDetection {
	if s == nil || s.m == nil {
		return nil
	}
	var matches []hitl.ActionDetection
	for _, hit := range EvaluateToolExec(s.m, s.observationFor(action)) {
		if !Escalates(hit.Level, posture) {
			continue
		}
		matches = append(matches, hitl.ActionDetection{Files: s.matchedFiles(action, hit), DetectionMatch: hitl.DetectionMatch{
			PackID:        hit.PackID,
			RuleID:        hit.RuleID,
			RuleTitle:     hit.RuleTitle,
			Level:         string(hit.Level),
			External:      hit.External,
			Local:         hit.Local,
			Unrecoverable: hit.Unrecoverable,
			Tagged:        hit.Tagged,
			CorrelationID: correlationID(SourceToolExec, hit, action.Scope.ChatSession(), action.Scope.ProjectDir, action.Invocation.Tool),
		}})
	}
	return matches
}

// matchedFiles returns the positions of the files a rule matched on: each that
// matches alone, or all when only their combination does. A rule that matches
// without any file is not about files.
func (s *GateSource) matchedFiles(action hitl.ProposedAction, hit Match) []int {
	files := len(action.Invocation.Files)
	if files == 0 {
		return nil
	}
	without := action
	without.Invocation.Files, without.Invocation.ResolvedFiles, without.Invocation.NativePathTargets = nil, nil, nil
	if s.m.matchesRule(hit, NewEvent(s.observationFor(without))) {
		return nil
	}
	var matched, all []int
	for i := range files {
		all = append(all, i)
		if s.m.matchesRule(hit, NewEvent(s.observationFor(action.OnlyFile(i)))) {
			matched = append(matched, i)
		}
	}
	if len(matched) == 0 {
		return all
	}
	return matched
}

// observationFor builds the synthetic event matched by detection rules.
func (s *GateSource) observationFor(action hitl.ProposedAction) ActionObservation {
	rawCommand := CommandTextForTool(action.Invocation.Tool, action.Invocation.Args)
	semantics := s.semantics.Resolve(action.Invocation.Tool, action.Resources.ApprovalCategory, action.Resources.ApprovalSubject, action.Invocation.Args)
	sockets := make([]SocketObservation, 0, len(action.Sockets.SocketGrants))
	for _, grant := range action.Sockets.SocketGrants {
		observation := SocketObservation{
			ApprovedPath:       grant.ApprovedPath,
			ResolvedPath:       grant.ResolvedPath,
			EffectiveAuthority: "outside_sandbox_daemon",
		}
		if scope, ok := action.Sockets.SocketScopes[capabilitygrants.SocketGrantPairKey(grant)]; ok {
			observation.Scope = string(scope)
			observation.GrantState = scope.ObservationState()
		}
		sockets = append(sockets, observation)
	}
	// Structured argv preserves the executor's process boundaries.
	plan, _ := commandsurface.PlanGroups(action.Invocation.Args)
	roots := effectReachRoots(action.Execution.Contained)
	processes := observedProcesses(action.Invocation.BoundStages, rawCommand, plan, commandBaseDir(action.Invocation.Args, action.Scope.ProjectDir))
	processReach := make([]string, 0, len(processes))
	for _, process := range processes {
		processReach = append(processReach, resolveProcessEffectReach(process, action, roots))
	}
	actionReach := EffectReachUnproven
	if len(action.Invocation.BoundStages) == 0 {
		actionReach = ResolveEffectReach(action.Invocation.Tool, action.Invocation.Args, action.Scope.ProjectDir, roots)
	}
	evObs := ActionObservation{
		Tool:                 action.Invocation.Tool,
		BoundStages:          toolcontract.CloneExecutionStages(action.Invocation.BoundStages),
		CommandLine:          rawCommand,
		Plan:                 plan,
		ProjectDir:           action.Scope.ProjectDir,
		SessionID:            action.Scope.ChatSession(),
		ActionID:             action.Invocation.ActionID,
		Boundary:             action.Execution.Contained,
		Sockets:              sockets,
		Visibility:           action.Egress.Visibility,
		DeclaredDestinations: action.Egress.DeclaredDestinations,
		// Structured calls project operations into the shared API-action field.
		APIActions:            append(semantics.APIActions, APIActionsFromStructuredArgs(action.Invocation.Args)...),
		ActionEffects:         semantics.ActionEffects,
		TargetScopes:          semantics.TargetScopes,
		PrincipalScopes:       semantics.PrincipalScopes,
		CredentialPersistence: semantics.CredentialPersistence,
		BulkAction:            semantics.BulkAction,
		AmountPresent:         semantics.AmountPresent,
		TargetPresent:         semantics.TargetPresent,
		// Structured tools expose arguments directly to rules.
		ToolArgs:           projectToolArgs(action.Invocation.Args),
		TargetFiles:        namedFiles(action),
		WrittenFiles:       writtenFiles(action),
		EffectReach:        actionReach,
		ProcessEffectReach: processReach,
	}
	return evObs
}

// writtenFiles are the files the action writes, replaces, removes or changes
// the mode of, whichever program or tool does it.
func writtenFiles(action hitl.ProposedAction) []string {
	var written []string
	for _, file := range action.ActionFiles() {
		if file.Change != hitl.FileRead && file.Change != hitl.FileStaging {
			written = append(written, file.Named, file.Path)
		}
	}
	for _, access := range action.Invocation.ApprovedFileAccess {
		if access.Access == pathgrant.AccessWrite && access.Path != "" {
			written = append(written, access.Path)
		}
	}
	return written
}

// namedFiles are the files the action names, whatever it does with them.
func namedFiles(action hitl.ProposedAction) []string {
	named := slices.Clone(action.Invocation.Files)
	for _, file := range action.ActionFiles() {
		named = append(named, file.Named, file.Path)
	}
	return named
}

// resolveProcessEffectReach judges one process from the directory it runs in.
func resolveProcessEffectReach(process commandProcess, action hitl.ProposedAction, roots []string) string {
	args := maps.Clone(action.Invocation.Args)
	if args == nil {
		args = map[string]any{}
	}
	projectDir := action.Scope.ProjectDir
	if args["cwd"] = process.directory; process.directory == "" {
		projectDir = ""
	}
	return resolveCommandEffectReach(action.Invocation.Tool, process.commandLine, args, projectDir, roots)
}

// MintedCredentialRule reports the rule that identified credential issuance.
func (s *GateSource) MintedCredentialRule(action hitl.ProposedAction) (hitl.DetectionMatch, bool) {
	if s == nil || s.m == nil {
		return hitl.DetectionMatch{}, false
	}
	hit, ok := s.m.MatchMint(NewEvent(s.observationFor(action)))
	if !ok {
		return hitl.DetectionMatch{}, false
	}
	return hitl.DetectionMatch{
		PackID:    hit.PackID,
		RuleID:    hit.RuleID,
		RuleTitle: hit.RuleTitle,
		Level:     string(hit.Level),
		Tagged:    hit.Tagged,
	}, true
}

// effectReachRoots returns roots proven by the applied boundary.
func effectReachRoots(contained hitl.Contained) []string {
	if len(contained.WriteRoots) > 0 {
		return contained.WriteRoots
	}
	return contained.Roots
}

// Escalates reports whether the match applies to the posture.
func (s *GateSource) Escalates(match hitl.DetectionMatch, posture gate.Posture) bool {
	return Escalates(Level(match.Level), posture)
}

// EgressSource adapts a Matcher to confine.EgressDetectionSource via citation fields.
type EgressSource struct{ m *Matcher }

// NewEgressSource wraps m for CONNECT-hold matching.
func NewEgressSource(m *Matcher) *EgressSource {
	return &EgressSource{m: m}
}

// Match builds an EgressEvent and returns the highest-severity egress match.
func (s *EgressSource) Match(observation EgressObservation, image, rawCommand string) (hitl.DetectionMatch, bool) {
	if s == nil || s.m == nil {
		return hitl.DetectionMatch{}, false
	}
	images := newCommandEvent("", rawCommand, "", true, "proxy", observation.SessionID, nil).Image
	if image = strings.TrimSpace(image); image != "" {
		images = append([]string{image}, images...)
	}
	observation.Image = uniqueStrings(append(observation.Image, images...))
	ev := NewEgressEvent(observation)
	hit, ok := s.m.MatchEgress(ev)
	if !ok {
		return hitl.DetectionMatch{}, false
	}
	return hitl.DetectionMatch{
		PackID:        hit.PackID,
		RuleID:        hit.RuleID,
		RuleTitle:     hit.RuleTitle,
		Level:         string(hit.Level),
		External:      hit.External,
		Local:         hit.Local,
		Unrecoverable: hit.Unrecoverable,
		Tagged:        hit.Tagged,
		CorrelationID: correlationID(SourceEgressObserved, hit, ev.SessionID, ev.DestinationHostname),
	}, true
}

func correlationID(source LogSource, hit Match, subjects ...string) string {
	parts := []string{string(source), hit.PackID, hit.RuleID, string(hit.Level)}
	parts = append(parts, subjects...)
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "det_" + base64.RawURLEncoding.EncodeToString(digest[:16])
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// Escalates reports whether the match applies to the posture.
func (s *EgressSource) Escalates(match hitl.DetectionMatch, posture gate.Posture) bool {
	return Escalates(Level(match.Level), posture)
}
