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
	if len(reviews) == 0 {
		return nil, nil, fmt.Errorf("capability review has no plans")
	}
	decision := &gate.Decision{Posture: gate.PostureLight}
	subject := ApprovalSubject{Kind: ApprovalSubjectActionSet, Title: "Allow command capabilities"}
	presentation := ApprovalPresentation{Action: "Use the listed capabilities", Tool: action.Invocation.Tool, Command: action.Presentation.Command}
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
	decision.ReasonKey = strings.Join(uniqueCopy(reasonKeys), "|")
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

func joinCapabilityCopy(a, b string) string {
	if b == "" || a == b {
		return a
	}
	return strings.TrimSpace(a + " " + b)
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
	required := map[string]bool{}
	for _, target := range targets {
		switch target.Kind {
		case api.ApprovalTargetKindSocket:
			required["socket"] = true
		case api.ApprovalTargetKindDirectIP:
			required["direct_ip"] = true
		case api.ApprovalTargetKindLocalPort:
			required["local_port"] = true
		case api.ApprovalTargetKindLocalListen:
			required["local_listen"] = true
		case api.ApprovalTargetKindLoopbackConnect:
			required["loopback_connect"] = true
		case api.ApprovalTargetKindSecret:
			required["secret"] = true
		case api.ApprovalTargetKindWriteRoot, api.ApprovalTargetKindCredentialFile, api.ApprovalTargetKindKeyMaterial:
			required["write_path"] = true
		case api.ApprovalTargetKindReadPath:
			required["read_path"] = true
		case api.ApprovalTargetKindPath:
			if access, _ := target.Details["access"].(string); access == string(pathgrant.AccessRead) {
				required["read_path"] = true
			} else {
				required["write_path"] = true
			}
		case api.ApprovalTargetKindControlPlaneRead, api.ApprovalTargetKindControlPlaneWrite:
			required[string(target.Kind)] = true
		default:
			required["action"] = true
		}
	}
	covered := map[string]bool{}
	for _, delta := range authority {
		switch delta.Kind {
		case AuthorityCurrentAction, AuthorityGrant:
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.Category == ApprovalGrantCategorySecret {
				covered["secret"] = true
				continue
			}
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.Path != nil {
				switch delta.Grant.Predicate.Path.Access {
				case pathgrant.AccessWrite:
					covered["write_path"] = true
				case pathgrant.AccessRead:
					covered["read_path"] = true
				}
			}
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.LocalPort != nil && delta.Grant.Predicate.LocalPort.Valid() {
				covered["local_port"] = true
				if delta.Grant.Predicate.LocalPort.Listen {
					covered["local_listen"] = true
				}
				if delta.Grant.Predicate.LocalPort.Connect {
					covered["loopback_connect"] = true
				}
			}
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.Socket != nil && delta.Grant.Predicate.Socket.Valid() {
				covered["socket"] = true
			}
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.DirectIP != nil && delta.Grant.Predicate.DirectIP.Valid() {
				covered["direct_ip"] = true
			}
			if delta.Kind == AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.ControlPlane != nil && delta.Grant.Predicate.ControlPlane.Valid() {
				covered["control_plane_"+string(delta.Grant.Predicate.ControlPlane.Binding.Access)] = true
			}
			if delta.Kind == AuthorityCurrentAction {
				covered["secret"] = true
				covered["local_port"] = true
				// Current-action covers the local-network and path axes on this spawn.
				covered["local_listen"] = true
				covered["loopback_connect"] = true
				covered["write_path"] = true
				covered["read_path"] = true
			}
			covered["action"] = true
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
