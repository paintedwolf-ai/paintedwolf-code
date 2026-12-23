package workeradmission

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

const (
	// CodeCoordinationRecordsDenied refuses starting or instructing a worker
	// when a records approval rule denies the coordination kind.
	CodeCoordinationRecordsDenied = "COORDINATION_RECORDS_DENIED"
	// CodeCoordinationRecordsProfileRequired refuses dispatching or starting a
	// worker when the coordinator or worker profile omits coordination records.
	CodeCoordinationRecordsProfileRequired = "COORDINATION_RECORDS_PROFILE_REQUIRED"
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

// ExtractCoordinationRecordsDenial returns a CoordinationRuleDenial only when
// denied is backed by a records-category deny rule (or an explicit denial with
// no matched-rule metadata). Plain tool deny rules (category "tool") are
// ignored so they are never misclassified as coordination-records denials.
func ExtractCoordinationRecordsDenial(denied bool, matched []CoordinationRuleMatch) *CoordinationRuleDenial {
	if !denied {
		return nil
	}
	if len(matched) == 0 {
		return &CoordinationRuleDenial{
			Category: "records",
			Pattern:  string(recordrelations.CoordinationKind),
		}
	}
	for _, m := range matched {
		if strings.TrimSpace(m.Category) != "records" {
			continue
		}
		eff := strings.TrimSpace(m.Effect)
		if eff != "" && eff != "deny" {
			continue
		}
		pat := strings.TrimSpace(m.Pattern)
		if pat == "" {
			pat = string(recordrelations.CoordinationKind)
		}
		return &CoordinationRuleDenial{
			Category: "records",
			Pattern:  pat,
			UnitID:   strings.TrimSpace(m.UnitID),
			PackID:   strings.TrimSpace(m.PackID),
			Scope:    strings.TrimSpace(m.Scope),
		}
	}
	return nil
}

// CoordinationRuleDenial identifies the records approval rule that denies the
// coordination kind.
type CoordinationRuleDenial struct {
	Category string
	Pattern  string
	RuleID   string
	UnitID   string
	PackID   string
	Scope    string
}

// RuleName returns a stable identifier naming the denying rule.
func (d CoordinationRuleDenial) RuleName() string {
	if s := strings.TrimSpace(d.UnitID); s != "" {
		return s
	}
	if s := strings.TrimSpace(d.RuleID); s != "" {
		return s
	}
	cat := strings.TrimSpace(d.Category)
	if cat == "" {
		cat = "records"
	}
	pat := strings.TrimSpace(d.Pattern)
	if pat == "" {
		pat = string(recordrelations.CoordinationKind)
	}
	return cat + ":" + pat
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
	// CheckRuleDenial evaluates active records approval rules for the
	// coordination kind. Returning an error fails closed.
	CheckRuleDenial func(ctx context.Context, projectID, sessionID, rootSessionID string) (*CoordinationRuleDenial, error)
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
	if err := g.checkProfile(ctx, in.SessionID, in.CallerProfile, tool, "", "coordinator_profile_missing_coordination", "caller_profile_unresolved"); err != nil {
		return err
	}
	workerProfile, err := g.resolveWorkerProfile(in.WorkerProfile, in.AgentType)
	if err != nil {
		return err
	}
	return g.checkProfile(ctx, in.SessionID, workerProfile, tool, in.AgentType, "worker_profile_missing_coordination", "worker_profile_unresolved")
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
	if err := g.checkProfile(ctx, in.SessionID, in.CallerProfile, tool, "", "coordinator_profile_missing_coordination", "caller_profile_unresolved"); err != nil {
		return err
	}
	workerProfile, err := g.resolveWorkerProfile(in.WorkerProfile, in.AgentType)
	if err != nil {
		return err
	}
	return g.checkProfile(ctx, in.SessionID, workerProfile, tool, in.AgentType, "worker_profile_missing_coordination", "worker_profile_unresolved")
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

// RuleDenial returns the rule that refuses starting and instructing workers for
// the session now, or nil when none does. CheckStart and CheckInstruct refuse by
// the same answer; an error refuses as well.
func (g *CoordinationRecordsGate) RuleDenial(ctx context.Context, projectID, sessionID, rootSessionID string) (*CoordinationRuleDenial, error) {
	if g == nil {
		return nil, &CoordinationAuthorityUnavailableError{Reason: "coordination_gate_unavailable"}
	}
	if g.CheckRuleDenial == nil {
		return nil, &CoordinationAuthorityUnavailableError{Reason: "approval_gate_unavailable"}
	}
	if strings.TrimSpace(rootSessionID) == "" {
		rootSessionID = sessionID
	}
	denial, err := g.CheckRuleDenial(ctx, projectID, sessionID, rootSessionID)
	if err != nil && !errors.Is(err, ErrCoordinationAuthorityUnavailable) {
		err = &CoordinationAuthorityUnavailableError{Reason: "approval_backend_failed", Cause: err}
	}
	return denial, err
}

func (g *CoordinationRecordsGate) checkRule(ctx context.Context, projectID, sessionID, rootSessionID, tool, worker string) error {
	denial, err := g.RuleDenial(ctx, projectID, sessionID, rootSessionID)
	if err != nil || denial == nil {
		return err
	}
	cat := strings.TrimSpace(denial.Category)
	if cat == "" {
		cat = "records"
	}
	pat := strings.TrimSpace(denial.Pattern)
	if pat == "" {
		pat = string(recordrelations.CoordinationKind)
	}
	data := map[string]any{
		"tool":          tool,
		"records_kind":  string(recordrelations.CoordinationKind),
		"rule_category": cat,
		"rule_pattern":  pat,
		"rule_id":       denial.RuleName(),
	}
	if s := strings.TrimSpace(denial.UnitID); s != "" {
		data["rule_unit_id"] = s
	}
	if s := strings.TrimSpace(denial.PackID); s != "" {
		data["rule_pack_id"] = s
	}
	if s := strings.TrimSpace(denial.Scope); s != "" {
		data["rule_scope"] = s
	}
	if s := strings.TrimSpace(worker); s != "" {
		data["worker"] = s
	}
	return &toolrejection.ToolReject{
		Code: CodeCoordinationRecordsDenied,
		Data: data,
	}
}

func (g *CoordinationRecordsGate) checkProfile(ctx context.Context, sessionID, profileID, tool, agentType, omissionReason, unresolvedReason string) error {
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
		"tool":             tool,
		"records_kind":     string(recordrelations.CoordinationKind),
		"records_profile":  profileID,
		"rejection_reason": omissionReason,
	}
	if s := strings.TrimSpace(agentType); s != "" {
		data["agent_type"] = s
	}
	return &toolrejection.ToolReject{
		Code: CodeCoordinationRecordsProfileRequired,
		Data: data,
	}
}
