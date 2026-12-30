package toolexecution

import (
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// SetSecretMatcher installs argument screening.
func (e *Secrets) SetSecretMatcher(m *secretmatch.Matcher) {
	if e == nil {
		return
	}
	e.secretMatcher = m
}

// processArgumentSurface is the card identity for arguments handed to a host process.
func processArgumentSurface(contract toolcontract.Contract) (secretmatch.ScreenSurface, bool) {
	surface := contract.SecretReferenceSurface
	return secretmatch.ScreenSurface(surface), surface.ProcessArguments()
}

// screenArgvSecrets checks egress-capable arguments, and any carrying held
// values, before execution.
func (e *Secrets) screenArgvSecrets(
	ctx context.Context,
	tool string,
	args map[string]any,
	tc tools.ToolContext,
) error {
	if e == nil {
		return nil
	}
	surface, screened := processArgumentSurface(tc.Invocation.Contract)
	if !screened {
		return nil
	}
	if !e.argvSecretsScreened(ctx, tc) {
		return nil
	}
	known, err := tc.Effects.Secrets.Matches(e.secretMatcher, func(string) bool { return true })
	if err != nil {
		return argvSecretFaultReject(ctx, e, tool, tc, surface, secretmatch.Match{}, secretmatch.NewAskFault(secretmatch.FaultStageScreenUnwired, err))
	}
	attribution := secretmatch.AskAttributionFrom(ctx)
	attribution.ProjectID = tc.Identity.ProjectID
	attribution.SessionID = tc.Identity.SessionID
	attribution.ToolCallID = tc.Identity.ToolCallID
	ctx = secretmatch.WithAskAttribution(ctx, attribution)
	classification := e.secretMatcher.ClassificationSnapshot(ctx)
	ctx = e.secretMatcher.WithClassifications(ctx, classification)
	raw := screenArgvSecretMatches(ctx, e.secretMatcher, args)
	for _, matches := range [][]secretmatch.Match{known, raw} {
		if len(matches) == 0 {
			continue
		}
		if err := e.screenArgvSecretGroup(ctx, tool, args, tc, surface, matches); err != nil {
			return err
		}
	}
	if err := e.secretMatcher.CheckClassification(ctx, classification); err != nil {
		return argvSecretFaultReject(ctx, e, tool, tc, surface, secretmatch.Match{}, err)
	}
	return nil
}

func (e *Secrets) screenArgvSecretGroup(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, surface secretmatch.ScreenSurface, matches []secretmatch.Match) error {
	match := matches[0]
	finding := argvSecretFinding(surface, tool, tc, match, matches)
	visitArgvStrings(ctx, args, "", func(label, value string) {
		for _, hit := range e.secretMatcher.ScreenLabeledContext(ctx, label, value) {
			if hit.Fingerprint == match.Fingerprint {
				finding.ReviewValue = secretmatch.ReviewValue(value, hit)
			}
		}
	})
	finding.SecretNames = secretmatch.ManagedNames(matches)
	if finding.Managed() {
		finding.Recipients = secretUseFrom(ctx)
		finding.ConnectPorts = e.requestedServiceConnections(ctx, tc)
		finding.RecipientsLocal = argvSecretRecipientsLocal(ctx)
	}
	if line := commandsurface.PrimaryCommandLine(args, nil); line != "" {
		finding.CommandLine = e.secretMatcher.RedactString(ctx, line)
	}
	return e.resolveArgumentSecretFinding(ctx, tool, tc, surface, match, finding)
}

// resolveArgumentSecretFinding asks about a finding, or applies recorded
// redaction decisions when approvals are disabled.
func (e *Secrets) resolveArgumentSecretFinding(
	ctx context.Context,
	tool string,
	tc tools.ToolContext,
	surface secretmatch.ScreenSurface,
	match secretmatch.Match,
	finding secretmatch.Alert,
) error {
	resolve := e.AskSecretScreen
	if e.Capabilities.approvalsDisabled != nil && e.Capabilities.approvalsDisabled(tc.ActiveRootPath()) {
		resolve = e.ResolveSecretScreenUnasked
	}
	resolution, err := resolve(ctx, finding)
	if err != nil {
		return argvSecretFaultReject(ctx, e, tool, tc, surface, match, err)
	}
	if !resolution.Decision.Blocks() {
		return nil
	}
	return argvSecretReject(ctx, e, tool, tc, surface, match, resolution)
}

// screenArgvSecretMatches preserves field labels and full field contents.
func screenArgvSecretMatches(ctx context.Context, matcher *secretmatch.Matcher, args map[string]any) []secretmatch.Match {
	var matches []secretmatch.Match
	visitArgvStrings(ctx, args, "", func(label, value string) {
		detected := matcher.ScreenLabeledContext(ctx, label, value)
		matches = append(matches, secretcap.ResolutionFrom(ctx).UnattributedMatches(value, detected, nil)...)
	})
	return matches
}

func visitArgvStrings(ctx context.Context, value any, label string, visit func(label, value string)) {
	if ctx == nil || ctx.Err() != nil {
		return
	}
	switch typed := value.(type) {
	case string:
		visit(label, typed)
	case []string:
		for _, item := range typed {
			visit(label, item)
		}
	case []any:
		for _, item := range typed {
			visitArgvStrings(ctx, item, label, visit)
		}
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			visit("", key)
			visitArgvStrings(ctx, typed[key], key, visit)
		}
	}
}

// actionCanEgress uses the executor's confinement request.
// argvSecretsScreened reports whether process arguments need a secret screen:
// they can leave the host, they name recipients, or they carry a value a person
// holds, which the handoff refuses without a reviewed release.
func (e *Secrets) argvSecretsScreened(ctx context.Context, tc tools.ToolContext) bool {
	return e.actionCanEgress(ctx, tc) || len(secretUseFrom(ctx)) > 0 || tc.Effects.Secrets.HoldsPersonValues()
}

func (e *Secrets) actionCanEgress(ctx context.Context, tc tools.ToolContext) bool {
	req := e.Boundary.actionConfineRequest(ctx, tc)
	if tc.Direct.DirectIPAuthorized && req.Egress != confine.EgressDirectIP {
		req.Egress = confine.EgressDirectIP
		req.SocksProxyEnv = false
	}
	return hitl.ContainedFromConfinement(confine.ConfinementFor(req, "secret_screen")).Egress != hitl.ContainedEgressDeny
}

func argvSecretFinding(
	surface secretmatch.ScreenSurface,
	tool string,
	tc tools.ToolContext,
	match secretmatch.Match,
	matches []secretmatch.Match,
) secretmatch.Alert {
	destination, label := argvSecretDestination(tc)
	return secretmatch.Alert{
		SessionID:        tc.Identity.SessionID,
		RootSessionID:    tc.ChatSessionID(),
		ProjectID:        tc.Identity.ProjectID,
		ProjectDir:       tc.ActiveRootPath(),
		ToolCallID:       tc.Identity.ToolCallID,
		Surface:          surface,
		DestinationID:    destination,
		DestinationLabel: label,
		RuleID:           match.RuleID,
		RuleTitle:        match.Title,
		GenericShape:     match.GenericShape,
		VarName:          match.VarName,
		Container:        match.Container,
		Occurrences:      len(matches),
		SourceKind:       secretmatch.SourceToolArgument,
		SourceTool:       tool,
		SourcePath:       "arguments",
		OriginKind:       secretmatch.OriginField,
		Fingerprints:     secretmatch.Fingerprints(matches),
	}
}

// argvSecretDestination describes the observable egress boundary.
func argvSecretDestination(tc tools.ToolContext) (string, string) {
	if tc.Direct.DirectIPAuthorized {
		return string(hitl.ContainedEgressDirectIP), "processes in this chat with direct network access"
	}
	return string(hitl.ContainedEgressProxy), "processes in this chat with mediated network access"
}

func stringArgOrEmpty(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	s, _ := args[key].(string)
	return strings.TrimSpace(s)
}

func argvSecretReject(
	ctx context.Context,
	e *Secrets,
	tool string,
	tc tools.ToolContext,
	surface secretmatch.ScreenSurface,
	match secretmatch.Match,
	resolution secretmatch.Resolution,
) error {
	tc.Effects.Secrets.Withhold(ctx)
	_, destination := fileSecretDestination(stringArgOrEmpty(tc.Effects.CanonicalArgs, "path"))
	if surface != secretmatch.SurfaceFile {
		_, destination = argvSecretDestination(tc)
	}
	reject := &toolrejection.ToolReject{
		Code: policycode.OutboundSecretDenied,
		Data: map[string]any{
			"surface": string(surface),
			"rule_id": strings.TrimSpace(match.RuleID),
			"shape":   strings.TrimSpace(match.GenericShape),
			"host":    destination,
		},
	}
	reject = toolrejection.WithUserGuidance(reject, resolution.Guidance)
	return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, nil, reject)
}

// argvSecretFaultReject distinguishes host faults from human decisions.
func argvSecretFaultReject(
	ctx context.Context,
	e *Secrets,
	tool string,
	tc tools.ToolContext,
	surface secretmatch.ScreenSurface,
	match secretmatch.Match,
	err error,
) error {
	stage := secretmatch.FaultStageRaise
	if fault, ok := secretmatch.Faulted(err); ok {
		stage = fault.Stage
	}
	return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, nil, &toolrejection.ToolReject{
		Code: policycode.OutboundSecretScreenFailed,
		Data: map[string]any{
			"surface":     string(surface),
			"rule_id":     strings.TrimSpace(match.RuleID),
			"shape":       strings.TrimSpace(match.GenericShape),
			"fault_stage": stage,
		},
	})
}
