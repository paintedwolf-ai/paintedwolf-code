package workeradmission

import (
	"context"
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

// CoordinationRecordsGate enforces coordination record eligibility for worker
// starts and instructions across both tool calls and future record writes.
type CoordinationRecordsGate struct {
	// ProfileAllowsCoordination reports whether profileID includes the
	// coordination record kind for sessionID.
	ProfileAllowsCoordination func(ctx context.Context, sessionID, profileID string) (bool, bool)
	// CheckRuleDenial reports whether an active records approval rule denies
	// the coordination kind for the given scope.
	CheckRuleDenial func(ctx context.Context, projectID, sessionID, rootSessionID, tool string) (*CoordinationRuleDenial, error)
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

// CheckStart enforces coordination record rules and profile eligibility for
// dispatching or starting a worker.
func (g *CoordinationRecordsGate) CheckStart(ctx context.Context, in CoordinationStartInput) error {
	if g == nil {
		return nil
	}
	if err := g.checkRule(ctx, in.ProjectID, in.SessionID, in.RootSessionID, in.Tool, ""); err != nil {
		return err
	}
	if err := g.checkProfile(ctx, in.SessionID, in.CallerProfile, in.Tool, "", "coordinator_profile_missing_coordination"); err != nil {
		return err
	}
	if err := g.checkProfile(ctx, in.SessionID, in.WorkerProfile, in.Tool, in.AgentType, "worker_profile_missing_coordination"); err != nil {
		return err
	}
	return nil
}

// CheckInstruct enforces coordination record rules and profile eligibility for
// instructing a worker or starting a new round.
func (g *CoordinationRecordsGate) CheckInstruct(ctx context.Context, in CoordinationInstructInput) error {
	if g == nil {
		return nil
	}
	if err := g.checkRule(ctx, in.ProjectID, in.SessionID, in.RootSessionID, in.Tool, in.Worker); err != nil {
		return err
	}
	if err := g.checkProfile(ctx, in.SessionID, in.CallerProfile, in.Tool, "", "coordinator_profile_missing_coordination"); err != nil {
		return err
	}
	if strings.TrimSpace(in.WorkerProfile) != "" {
		if err := g.checkProfile(ctx, in.SessionID, in.WorkerProfile, in.Tool, in.AgentType, "worker_profile_missing_coordination"); err != nil {
			return err
		}
	}
	return nil
}

func (g *CoordinationRecordsGate) checkRule(ctx context.Context, projectID, sessionID, rootSessionID, tool, worker string) error {
	if g.CheckRuleDenial == nil {
		return nil
	}
	denial, err := g.CheckRuleDenial(ctx, projectID, sessionID, rootSessionID, tool)
	if err != nil {
		return err
	}
	if denial == nil {
		return nil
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

func (g *CoordinationRecordsGate) checkProfile(ctx context.Context, sessionID, profileID, tool, agentType, reason string) error {
	if g.ProfileAllowsCoordination == nil {
		return nil
	}
	profileID = strings.TrimSpace(profileID)
	if profileID == "" {
		return nil
	}
	allowed, ok := g.ProfileAllowsCoordination(ctx, sessionID, profileID)
	if !ok || allowed {
		return nil
	}
	data := map[string]any{
		"tool":             tool,
		"records_kind":     string(recordrelations.CoordinationKind),
		"records_profile":  profileID,
		"rejection_reason": reason,
	}
	if s := strings.TrimSpace(agentType); s != "" {
		data["agent_type"] = s
	}
	return &toolrejection.ToolReject{
		Code: CodeCoordinationRecordsProfileRequired,
		Data: data,
	}
}
