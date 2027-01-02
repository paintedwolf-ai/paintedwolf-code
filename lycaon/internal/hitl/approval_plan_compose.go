package hitl

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrNoCommonApprovalDuration keeps incompatible reviews separate.
var ErrNoCommonApprovalDuration = errors.New("capabilities have no common approval duration")

// ComposedApprovalAction is the action a composed plan is bound to: a single
// review keeps its own plan, so it keeps its own action too.
func ComposedApprovalAction(action ProposedAction, reviews []*PreparedApproval) ProposedAction {
	if len(reviews) == 1 && reviews[0].Request.ProposedAction != nil {
		return *reviews[0].Request.ProposedAction
	}
	return action
}

// ComposeCapabilityApprovals intersects durations and preserves each plan’s
// authority. Publish the plan with ComposedApprovalAction.
func ComposeCapabilityApprovals(action ProposedAction, reviews []*PreparedApproval) (*ApprovalPlan, *gate.Decision, error) {
	return composeApprovals(action, reviews, "Allow command capabilities", "Use the listed capabilities")
}

// ComposeRowApprovals makes one card of the rows of a commit, which are accepted
// or declined together, and returns the action that the card is about.
func ComposeRowApprovals(toolCallID string, reviews []*PreparedApproval) (ProposedAction, *ApprovalPlan, *gate.Decision, error) {
	if len(reviews) == 0 {
		return ProposedAction{}, nil, nil, fmt.Errorf("row review has no plans")
	}
	var titles, actions []string
	var content ActionMutations
	rows, requests := make([]*RowOperation, len(reviews)), make([]any, len(reviews))
	for i, review := range reviews {
		if review.Request.ProposedAction == nil || review.Request.ProposedAction.Invocation.Row == nil {
			return ProposedAction{}, nil, nil, fmt.Errorf("row review is not about a row")
		}
		rows[i], requests[i] = review.Request.ProposedAction.Invocation.Row, review.Request.ProposedAction.Invocation.Args
		part := review.Request.ProposedAction.Mutations
		content.FileChanges = append(content.FileChanges, part.FileChanges...)
		content.AgentPolicy = append(content.AgentPolicy, part.AgentPolicy...)
		content.RecoveryLoss = content.RecoveryLoss || part.RecoveryLoss
		content.Repositories += part.Repositories
		content.ContentReview = content.ContentReview || part.ContentReview
		content.WorkflowReview = firstNonEmpty(content.WorkflowReview, part.WorkflowReview)
		if plan := review.Request.ApprovalPlan; plan != nil {
			titles, actions = append(titles, plan.Subject.Title), append(actions, plan.Presentation.Action)
		}
	}
	first := reviews[0].Request.ProposedAction
	action := ProposedAction{
		Invocation: ActionInvocation{
			Tool: first.Invocation.Tool, ToolCallID: toolCallID, ActionID: first.Invocation.ActionID,
			Row: joinRows(rows), Args: map[string]any{"requests": requests},
		},
		Mutations: content,
		Scope:     first.Scope, Resources: first.Resources,
	}
	for _, review := range reviews {
		action.Invocation.addFiles(*review.Request.ProposedAction)
	}
	plan, decision, err := composeApprovals(action, reviews, strings.Join(uniqueCopy(titles), ", "), strings.Join(uniqueCopy(actions), ", "))
	return action, plan, decision, err
}

func composeApprovals(action ProposedAction, reviews []*PreparedApproval, title, act string) (*ApprovalPlan, *gate.Decision, error) {
	if len(reviews) == 0 {
		return nil, nil, fmt.Errorf("capability review has no plans")
	}
	decision := &gate.Decision{Posture: gate.PostureLight}
	subject := ApprovalSubject{Kind: ApprovalSubjectActionSet, Title: title}
	presentation := ApprovalPresentation{Action: act, Tool: presentedTool(action), Command: action.Presentation.Command}
	var reasons []api.ApprovalGate
	var reasonKeys []string
	var held *HeldRelease
	expectedCallID := action.Invocation.ToolCallID
	plans := make([]*ApprovalPlan, 0, len(reviews))
	var pathSubjects []ApprovalPathSubject
	for _, review := range reviews {
		req := review.Request
		callMatch := req.ToolCallID == expectedCallID
		if expectedCallID == "" {
			callMatch = req.ToolCallID == "" || (action.Invocation.ActionID != "" && req.ToolCallID == action.Invocation.ActionID)
		}
		if req.ApprovalPlan == nil || req.Decision == nil || req.ProposedAction == nil || req.ProjectID != action.Scope.ProjectID ||
			req.SessionID != action.Scope.SessionID || !callMatch {
			return nil, nil, fmt.Errorf("capability review has incomplete or foreign contributions")
		}
		partActionID := req.ProposedAction.Invocation.ActionID
		if partActionID != "" && action.Invocation.ActionID != "" && partActionID != action.Invocation.ActionID && (expectedCallID == "" || partActionID != expectedCallID) {
			return nil, nil, fmt.Errorf("capability review has incomplete or foreign contributions")
		}
		plan := req.ApprovalPlan
		if err := plan.Validate(); err != nil {
			return nil, nil, err
		}
		if plan.Stage != ApprovalStagePreSpawn && plan.Stage != ApprovalStagePreDial {
			return nil, nil, fmt.Errorf("capability review crosses approval stages")
		}
		plans = append(plans, plan)
		pathSubjects = append(pathSubjects, plan.PathSubjects...)
		held = held.merged(plan.Held)
		subject.Targets = append(subject.Targets, plan.Subject.Targets...)
		reasons = append(reasons, plan.Reasons...)
		decision.Posture = gate.Stricter(decision.Posture, req.Decision.Posture)
		decision.Cited = append(decision.Cited, req.Decision.Cited...)
		reasonKeys = append(reasonKeys, req.Decision.ReasonSegments()...)
		part := plan.Presentation
		band, code := MaxConsequence(api.ConsequenceBand(part.ConsequenceBand), api.ConsequenceCode(part.ConsequenceCode), req.ConsequenceBand, req.ConsequenceCode)
		part.ConsequenceBand, part.ConsequenceCode = string(band), string(code)
		mergeCapabilityPresentation(&presentation, part)
	}
	if len(reviews) == 1 {
		return reviews[0].Request.ApprovalPlan, reviews[0].Request.Decision, nil
	}
	reasons = compactGates(reasons)
	if len(reasons) == 0 {
		return nil, nil, fmt.Errorf("capability review has no gate reasons")
	}
	decision.Primary, decision.Also = reasons[0], reasons[1:]
	uniqueSegments := uniqueCopy(reasonKeys)
	decision.ReasonKey = strings.Join(uniqueSegments, "|")
	for _, seg := range uniqueSegments {
		if parsed, ok := gate.ParseReasonSegment(seg); ok {
			decision.Reasons = append(decision.Reasons, parsed)
		}
	}
	presentation.Gate = decision.Primary
	options := combinedCapabilityOptions(plans)
	if !slices.ContainsFunc(options, func(option ApprovalOption) bool { return !option.Disabled }) {
		return nil, nil, ErrNoCommonApprovalDuration
	}
	options = append(options, combinedCapabilityQuiet(plans, options)...)
	allPathAccess := len(plans) > 0 && len(pathSubjects) > 0
	for _, p := range plans {
		if p.Subject.Kind != ApprovalSubjectPathAccess {
			allPathAccess = false
			break
		}
	}
	if allPathAccess {
		subject.Kind = ApprovalSubjectPathAccess
		subject.Title = pathAccessTitle(pathSubjects)
		presentation.Action = subject.Title
	}
	plan, err := NewApprovalPlanWithPathSubjects(action, ApprovalStagePreSpawn, subject, presentation, reasons, options, pathSubjects, FaceContext{})
	if err != nil {
		return nil, nil, err
	}
	plan, err = plan.WithHeld(held)
	return plan, decision, err
}

// combinedCapabilityQuiet retains each plan's chat-scoped quiet authority.
func combinedCapabilityQuiet(plans []*ApprovalPlan, combined []ApprovalOption) []ApprovalOption {
	if quietGrantSource(combined) == nil {
		return nil
	}
	var quiet *ApprovalOption
	for _, plan := range plans {
		for _, option := range plan.Options {
			if option.Kind != ApprovalOptionQuiet || option.Disabled {
				continue
			}
			if quiet == nil {
				copy := option
				copy.ID, copy.Authority = "capabilities_quiet_chat", nil
				quiet = &copy
			} else {
				quiet.Coverage = joinCapabilityCopy(quiet.Coverage, option.Coverage)
			}
			for _, delta := range option.Authority {
				if delta.Kind == AuthorityAskQuiet {
					quiet.Authority = append(quiet.Authority, delta)
				}
			}
		}
	}
	if quiet == nil || len(quiet.Authority) == 0 {
		return nil
	}
	return []ApprovalOption{*quiet}
}

func mergeCapabilityPresentation(out *ApprovalPresentation, in ApprovalPresentation) {
	for _, change := range in.FileChanges {
		if !slices.Contains(out.FileChanges, change) {
			out.FileChanges = append(out.FileChanges, change)
		}
	}
	out.Lead = joinCapabilityCopy(out.Lead, in.Lead)
	out.Impact = joinCapabilityCopy(out.Impact, in.Impact)
	out.Who = joinCapabilityCopy(out.Who, in.Who)
	out.IfWrong = joinCapabilityCopy(out.IfWrong, in.IfWrong)
	out.AllowLine = joinCapabilityCopy(out.AllowLine, in.AllowLine)
	out.Cited = append(out.Cited, in.Cited...)
	out.ApprovalRules = append(out.ApprovalRules, in.ApprovalRules...)
	if in.Detection != nil {
		out.Detection = in.Detection
	}
	if in.Location != nil {
		out.Location = in.Location
	}
	band, code := MaxConsequence(api.ConsequenceBand(out.ConsequenceBand), api.ConsequenceCode(out.ConsequenceCode), api.ConsequenceBand(in.ConsequenceBand), api.ConsequenceCode(in.ConsequenceCode))
	out.ConsequenceBand, out.ConsequenceCode = string(band), string(code)
}

// joinCapabilityCopy adds the statements of b that a does not make, one a line.
func joinCapabilityCopy(a, b string) string {
	lines := uniqueCopy(strings.Split(a+"\n"+b, "\n"))
	return strings.Join(slices.DeleteFunc(lines, func(line string) bool { return strings.TrimSpace(line) == "" }), "\n")
}

func uniqueCopy(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	return out
}

func combinedCapabilityOptions(plans []*ApprovalPlan) []ApprovalOption {
	var out []ApprovalOption
	seenRung := map[ApprovalOptionRung]bool{}
	for _, candidate := range plans[0].Options {
		if candidate.Group != "" || candidate.Kind == ApprovalOptionQuiet || candidate.DecisionAction != ApprovalOptionApprove {
			continue
		}
		if seenRung[candidate.Rung] {
			continue
		}
		seenRung[candidate.Rung] = true
		option := candidate
		option.ID = "capabilities_" + string(option.Rung)
		option.Authority = append([]ApprovalAuthorityDelta(nil), candidate.Authority...)
		for _, plan := range plans[1:] {
			matching, ok := capabilityOptionAtRung(plan, candidate)
			if !ok {
				option.Disabled = true
				option.Note = "Choose a duration supported by every listed capability."
				continue
			}
			option.Authority = append(option.Authority, matching.Authority...)
			option.Coverage = joinCapabilityCopy(option.Coverage, matching.Coverage)
			option.ExpiresWhen = joinCapabilityCopy(option.ExpiresWhen, matching.ExpiresWhen)
			option.ReaskWhen = joinCapabilityCopy(option.ReaskWhen, matching.ReaskWhen)
		}
		out = append(out, option)
	}
	return out
}

func capabilityOptionAtRung(plan *ApprovalPlan, candidate ApprovalOption) (ApprovalOption, bool) {
	for _, option := range plan.Options {
		if !option.Disabled && option.Group == "" && option.Kind != ApprovalOptionQuiet &&
			option.DecisionAction == ApprovalOptionApprove && option.Rung == candidate.Rung && option.Scope == candidate.Scope {
			return option, true
		}
	}
	return ApprovalOption{}, false
}

func (p ApprovalPlan) OptionContinues(option ApprovalOption) bool {
	if option.Kind == ApprovalOptionRedacted || option.Kind == ApprovalOptionTracked {
		return p.Subject.Kind == ApprovalSubjectSecret
	}
	if p.Subject.Kind == ApprovalSubjectActionSet {
		return actionSetOptionContinues(p.Subject.Targets, option.Authority)
	}
	if p.Subject.Kind == ApprovalSubjectPathAccess {
		return pathAccessOptionContinues(p.PathSubjects, option.Authority)
	}
	for _, delta := range option.Authority {
		switch p.Subject.Kind {
		case ApprovalSubjectAction, ApprovalSubjectDestinationSet, ApprovalSubjectSecret, ApprovalSubjectPackageSet, ApprovalSubjectProcessControl, ApprovalSubjectCredentialStore, ApprovalSubjectHostExecution:
			if delta.Kind == AuthorityCurrentAction || delta.Kind == AuthorityGrant {
				return true
			}
		case ApprovalSubjectSocketSet:
			if delta.Kind == AuthorityGrant && delta.Grant != nil &&
				(delta.Grant.Scope == ApprovalGrantScopeOnce || delta.Grant.Scope == ApprovalGrantScopeChat) &&
				delta.Grant.Predicate.Socket != nil && delta.Grant.Predicate.Socket.Valid() {
				return true
			}
		case ApprovalSubjectDirectIP:
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.DirectIP != nil && delta.Grant.Predicate.DirectIP.Valid() {
				return true
			}
		case ApprovalSubjectLocalPort:
			if delta.Kind == AuthorityCurrentAction ||
				(delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.Category == ApprovalGrantCategoryLocalPort && delta.Grant.Predicate.LocalPort != nil && delta.Grant.Predicate.LocalPort.Valid()) {
				return true
			}
		case ApprovalSubjectPathAccess, ApprovalSubjectActionSet:
		}
	}
	return false
}

func pathAccessOptionContinues(subjects []ApprovalPathSubject, authority []ApprovalAuthorityDelta) bool {
	if len(subjects) == 0 {
		return false
	}
	for _, delta := range authority {
		if delta.Kind == AuthorityCurrentAction ||
			(delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.ControlPlane != nil) {
			return true
		}
	}
	pathDeltas := make([]*pathgrant.Path, 0, len(authority))
	for _, delta := range authority {
		if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.Path != nil {
			pathDeltas = append(pathDeltas, delta.Grant.Predicate.Path)
		}
	}
	if len(pathDeltas) < len(subjects) {
		return false
	}
	for i, subj := range subjects {
		if !pathDeltas[i].Access.Permits(subj.Access) {
			return false
		}
	}
	return true
}

func actionSetOptionContinues(targets []ApprovalTarget, authority []ApprovalAuthorityDelta) bool {
	required := map[coverageAxis]bool{}
	for _, target := range targets {
		axis, ok := requiredCoverageAxis(target)
		if !ok {
			return false
		}
		required[axis] = true
	}
	covered := map[coverageAxis]bool{}
	for _, delta := range authority {
		switch delta.Kind {
		case AuthorityCurrentAction, AuthorityGrant:
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.Category == ApprovalGrantCategorySecret {
				covered[axisSecret] = true
				continue
			}
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.Path != nil {
				switch delta.Grant.Predicate.Path.Access {
				case pathgrant.AccessWrite:
					covered[axisWritePath] = true
				case pathgrant.AccessRead:
					covered[axisReadPath] = true
				}
			}
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.LocalPort != nil && delta.Grant.Predicate.LocalPort.Valid() {
				covered[axisLocalPort] = true
				if delta.Grant.Predicate.LocalPort.Listen {
					covered[axisLocalListen] = true
				}
				if delta.Grant.Predicate.LocalPort.Connect {
					covered[axisLoopbackConnect] = true
				}
			}
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.Socket != nil && delta.Grant.Predicate.Socket.Valid() {
				covered[axisSocket] = true
			}
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.DirectIP != nil && delta.Grant.Predicate.DirectIP.Valid() {
				covered[axisDirectIP] = true
			}
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.ControlPlane != nil && delta.Grant.Predicate.ControlPlane.Valid() {
				if axis, ok := controlPlaneCoverageAxis(delta.Grant.Predicate.ControlPlane.Binding.Access); ok {
					covered[axis] = true
				}
			}
			if delta.Kind == AuthorityCurrentAction {
				covered[axisSecret] = true
				covered[axisLocalPort] = true
				// Current-action covers the local-network and path axes on this spawn.
				covered[axisLocalListen] = true
				covered[axisLoopbackConnect] = true
				covered[axisWritePath] = true
				covered[axisReadPath] = true
			}
			covered[axisAction] = true
		case AuthorityAskQuiet, AuthorityTrustDestination:
		}
	}
	if len(required) == 0 {
		return false
	}
	for axis := range required {
		if !covered[axis] {
			return false
		}
	}
	return true
}
