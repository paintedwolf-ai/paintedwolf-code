package workeradmission

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// ErrCoordinationAuthorityUnavailable reports that coordination eligibility
// could not be verified because the profile boundary, agent catalog, or
// approval gate was unavailable or returned an unresolved profile.
var ErrCoordinationAuthorityUnavailable = errors.New("coordination records authority unavailable")

// CoordinationAuthorityUnavailableError is a typed unavailability error
// distinct from a known profile omission or a records deny rule.
type CoordinationAuthorityUnavailableError struct {
	Reason  string
	Profile string
	Agent   string
	Cause   error
}

func (e *CoordinationAuthorityUnavailableError) Error() string {
	var base string
	if e.Profile != "" {
		base = fmt.Sprintf("coordination records authority unavailable (%s for profile %q)", e.Reason, e.Profile)
	} else if e.Agent != "" {
		base = fmt.Sprintf("coordination records authority unavailable (%s for agent %q)", e.Reason, e.Agent)
	} else {
		base = fmt.Sprintf("coordination records authority unavailable (%s)", e.Reason)
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", base, e.Cause)
	}
	return base
}

func (e *CoordinationAuthorityUnavailableError) Unwrap() []error {
	if e.Cause != nil {
		return []error{ErrCoordinationAuthorityUnavailable, e.Cause}
	}
	return []error{ErrCoordinationAuthorityUnavailable}
}

// CoordinationRuleMatch describes one matched approval rule evaluated against
// the records:coordination subject.
type CoordinationRuleMatch struct {
	Category string
	Pattern  string
	Effect   string
	UnitID   string
	PackID   string
	Scope    string
}

// CoordinationRuleFrom returns the records rule that decided, or nil when none
// did. Rules on tools say nothing about coordination records. A denial that
// names no rule at all counts as one on coordination records.
func CoordinationRuleFrom(denied bool, matched []CoordinationRuleMatch) *CoordinationRule {
	effect := "ask"
	if denied {
		effect = "deny"
		if len(matched) == 0 {
			return &CoordinationRule{}
		}
	}
	for _, m := range matched {
		if strings.TrimSpace(m.Category) != recordrelations.ApprovalCategory {
			continue
		}
		if eff := strings.TrimSpace(m.Effect); eff != effect && (eff != "" || !denied) {
			continue
		}
		return &CoordinationRule{
			Asks:    !denied,
			Pattern: strings.TrimSpace(m.Pattern),
			UnitID:  strings.TrimSpace(m.UnitID),
			PackID:  strings.TrimSpace(m.PackID),
			Scope:   strings.TrimSpace(m.Scope),
		}
	}
	return nil
}

// CoordinationRule identifies the records approval rule on the coordination
// kind: it denies, or asks the person when Asks is set.
type CoordinationRule struct {
	Asks    bool
	Pattern string
	UnitID  string
	PackID  string
	Scope   string
}

// RuleName returns a stable identifier naming the rule.
func (d CoordinationRule) RuleName() string {
	if d.UnitID != "" {
		return d.UnitID
	}
	return recordrelations.ApprovalCategory + ":" + d.pattern()
}

func (d CoordinationRule) pattern() string {
	if d.Pattern != "" {
		return d.Pattern
	}
	return string(recordrelations.CoordinationKind)
}

// CoordinationRecordsGate enforces affirmative coordination record eligibility
// for worker starts, instructions, and continuations across both tool calls
// and record writes.
type CoordinationRecordsGate struct {
	// ProfileAllowsCoordination reports whether profileID includes the
	// coordination record kind for sessionID. ok=false indicates an unknown or
	// unavailable profile and fails closed with CoordinationAuthorityUnavailableError.
	ProfileAllowsCoordination func(ctx context.Context, sessionID, profileID string) (allowed bool, ok bool)
	// ResolveAgentProfile resolves an agent type to its tool profile ID.
	ResolveAgentProfile func(agentType string) (profileID string, ok bool)
	// CheckRule evaluates active records approval rules for the
	// coordination kind. Returning an error fails closed.
	CheckRule func(ctx context.Context, projectID, sessionID, rootSessionID string) (*CoordinationRule, error)
}

// CoordinationStartInput describes a worker start or dispatch to check.
type CoordinationStartInput struct {
	Tool          string
	ProjectID     string
	SessionID     string
	RootSessionID string
	CallerProfile string
	WorkerProfile string
	AgentType     string
}

// CoordinationInstructInput describes a worker instruction or new-round start to check.
type CoordinationInstructInput struct {
	Tool          string
	ProjectID     string
	SessionID     string
	RootSessionID string
	CallerProfile string
	WorkerProfile string
	Worker        string
	AgentType     string
}

// CheckStart enforces affirmative coordination record eligibility and rule
// evaluation for dispatching or starting a worker.
func (g *CoordinationRecordsGate) CheckStart(ctx context.Context, in CoordinationStartInput) error {
	if g == nil {
		return &CoordinationAuthorityUnavailableError{Reason: "coordination_gate_unavailable"}
	}
	tool := strings.TrimSpace(in.Tool)
	if tool == "" {
		tool = "task"
	}
	if err := g.checkRule(ctx, in.ProjectID, in.SessionID, in.RootSessionID, tool, ""); err != nil {
		return err
	}
	if err := g.checkProfile(ctx, in.SessionID, in.CallerProfile, tool, "", "caller_profile_unresolved"); err != nil {
		return err
	}
	workerProfile, err := g.resolveWorkerProfile(in.WorkerProfile, in.AgentType)
	if err != nil {
		return err
	}
	return g.checkProfile(ctx, in.SessionID, workerProfile, tool, in.AgentType, "worker_profile_unresolved")
}

// CheckInstruct enforces affirmative coordination record eligibility and rule
// evaluation for instructing a worker or starting a new round.
func (g *CoordinationRecordsGate) CheckInstruct(ctx context.Context, in CoordinationInstructInput) error {
	if g == nil {
		return &CoordinationAuthorityUnavailableError{Reason: "coordination_gate_unavailable"}
	}
	tool := strings.TrimSpace(in.Tool)
	if tool == "" {
		tool = "instruct_worker"
	}
	if err := g.checkRule(ctx, in.ProjectID, in.SessionID, in.RootSessionID, tool, in.Worker); err != nil {
		return err
	}
	if err := g.checkProfile(ctx, in.SessionID, in.CallerProfile, tool, "", "caller_profile_unresolved"); err != nil {
		return err
	}
	workerProfile, err := g.resolveWorkerProfile(in.WorkerProfile, in.AgentType)
	if err != nil {
		return err
	}
	return g.checkProfile(ctx, in.SessionID, workerProfile, tool, in.AgentType, "worker_profile_unresolved")
}

func (g *CoordinationRecordsGate) resolveWorkerProfile(explicitProfile, agentType string) (string, error) {
	if p := strings.TrimSpace(explicitProfile); p != "" {
		return p, nil
	}
	agentType = strings.TrimSpace(agentType)
	if agentType == "" {
		return "", &CoordinationAuthorityUnavailableError{Reason: "worker_agent_unresolved"}
	}
	if g.ResolveAgentProfile == nil {
		return "", &CoordinationAuthorityUnavailableError{Reason: "agent_catalog_unavailable", Agent: agentType}
	}
	p, ok := g.ResolveAgentProfile(agentType)
	p = strings.TrimSpace(p)
	if !ok || p == "" {
		return "", &CoordinationAuthorityUnavailableError{Reason: "worker_profile_unresolved", Agent: agentType}
	}
	return p, nil
}

// Rule returns the rule that refuses starting and instructing workers for the
// session now, or asks the person first, or nil when none does. CheckStart and
// CheckInstruct refuse by the same answer; an error refuses as well.
func (g *CoordinationRecordsGate) Rule(ctx context.Context, projectID, sessionID, rootSessionID string) (*CoordinationRule, error) {
	if g == nil {
		return nil, &CoordinationAuthorityUnavailableError{Reason: "coordination_gate_unavailable"}
	}
	if g.CheckRule == nil {
		return nil, &CoordinationAuthorityUnavailableError{Reason: "approval_gate_unavailable"}
	}
	if strings.TrimSpace(rootSessionID) == "" {
		rootSessionID = sessionID
	}
	rule, err := g.CheckRule(ctx, projectID, sessionID, rootSessionID)
	if err != nil && !errors.Is(err, ErrCoordinationAuthorityUnavailable) {
		err = &CoordinationAuthorityUnavailableError{Reason: "approval_backend_failed", Cause: err}
	}
	return rule, err
}

// AsksPerson reports whether a person answers before a worker is started or
// instructed. The automatic rounds that follow belong to the answered call.
func (g *CoordinationRecordsGate) AsksPerson(ctx context.Context, projectID, sessionID, rootSessionID string) (bool, error) {
	rule, err := g.Rule(ctx, projectID, sessionID, rootSessionID)
	return rule != nil && rule.Asks, err
}

func (g *CoordinationRecordsGate) checkRule(ctx context.Context, projectID, sessionID, rootSessionID, tool, worker string) error {
	rule, err := g.Rule(ctx, projectID, sessionID, rootSessionID)
	if err != nil || rule == nil || rule.Asks {
		return err
	}
	data := map[string]any{
		"tool":          tool,
		"records_kind":  string(recordrelations.CoordinationKind),
		"rule_category": recordrelations.ApprovalCategory,
		"rule_pattern":  rule.pattern(),
		"rule_id":       rule.RuleName(),
	}
	if rule.UnitID != "" {
		data["rule_unit_id"] = rule.UnitID
	}
	if rule.PackID != "" {
		data["rule_pack_id"] = rule.PackID
	}
	if rule.Scope != "" {
		data["rule_scope"] = rule.Scope
	}
	if s := strings.TrimSpace(worker); s != "" {
		data["worker"] = s
	}
	return &toolrejection.ToolReject{
		Code: policycode.CoordinationRecordsDenied,
		Data: data,
	}
}

func (g *CoordinationRecordsGate) checkProfile(ctx context.Context, sessionID, profileID, tool, agentType, unresolvedReason string) error {
	if g.ProfileAllowsCoordination == nil {
		return &CoordinationAuthorityUnavailableError{Reason: "profile_boundary_unavailable"}
	}
	profileID = strings.TrimSpace(profileID)
	if profileID == "" {
		return &CoordinationAuthorityUnavailableError{Reason: unresolvedReason, Agent: strings.TrimSpace(agentType)}
	}
	allowed, ok := g.ProfileAllowsCoordination(ctx, sessionID, profileID)
	if !ok {
		return &CoordinationAuthorityUnavailableError{Reason: "profile_unavailable", Profile: profileID, Agent: strings.TrimSpace(agentType)}
	}
	if allowed {
		return nil
	}
	data := map[string]any{
		"tool":            tool,
		"records_kind":    string(recordrelations.CoordinationKind),
		"records_profile": profileID,
	}
	if s := strings.TrimSpace(agentType); s != "" {
		data["agent_type"] = s
	}
	return &toolrejection.ToolReject{
		Code: policycode.CoordinationRecordsProfileRequired,
		Data: data,
	}
}
