package settings

import (
	"context"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
)

// BypassApprovalGate asks nothing. The same switch drops confinement
// (confine.BypassEnabled); the path resolver still refuses the control plane.
type BypassApprovalGate struct{}

// NewBypassApprovalGate returns a gate that never asks.
func NewBypassApprovalGate() hitl.ApprovalGate { return BypassApprovalGate{} }

// Evaluate asks nothing.
func (BypassApprovalGate) Evaluate(context.Context, hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	return &hitl.ApprovalResult{}, nil
}

// RulesForPath returns nothing under bypass.
func (BypassApprovalGate) RulesForPath(context.Context, hitl.ActionScope, string) (asking, denying []hitl.ApprovalRuleMatch, err error) {
	return nil, nil, nil
}

// ReadHolds holds nothing.
func (BypassApprovalGate) ReadHolds(context.Context, hitl.ProposedAction) *hitl.ReadHolds { return nil }

func (BypassApprovalGate) GrantOffers(hitl.ProposedAction, *hitl.ApprovalResult) ([]hitl.ApprovalGrantOffer, error) {
	return nil, nil
}

func (BypassApprovalGate) AbsorbedGrantOffers(hitl.ProposedAction, *hitl.ApprovalResult) ([]hitl.ApprovalGrantOffer, error) {
	return nil, nil
}

func (BypassApprovalGate) ApplyGrant(hitl.ApprovalGrant) (bool, error) { return false, nil }

func (BypassApprovalGate) GrantCovers(hitl.ProposedAction) bool { return false }

func (BypassApprovalGate) HostResourceLeaseCovers(hitl.ProposedAction) bool { return false }

func (BypassApprovalGate) RevokeGrant(string) (bool, error) { return false, nil }

func (BypassApprovalGate) RevokeGrantInstalledBy(string, string) (bool, error) { return false, nil }

func (BypassApprovalGate) ListGrants(string) []hitl.ApprovalGrant { return nil }

// PathGrants returns nothing under bypass.
func (BypassApprovalGate) PathGrants(string, string) []pathgrant.Path { return nil }

// PathRules is empty: the switch turns the person's rules off with the gate.
func (BypassApprovalGate) PathRules(context.Context, hitl.ActionScope) []pathrule.Rule { return nil }

// ClosedPersonalPlaces is empty: nothing asks.
func (BypassApprovalGate) ClosedPersonalPlaces(context.Context, hitl.ActionScope) []string {
	return nil
}

// PortGrants returns nothing under bypass.
func (BypassApprovalGate) PortGrants(string, string) []hitl.LocalPort { return nil }

func (BypassApprovalGate) SecretFingerprintsCovered(string, string, string, string, []string) bool {
	return false
}

// Bypass carries no standing redaction choice.
func (BypassApprovalGate) SecretRedactionStanding(string, []string) bool { return false }

func (BypassApprovalGate) PutAskQuiet(hitl.AskQuiet, int) (hitl.AskQuiet, bool) {
	return hitl.AskQuiet{}, false
}

func (BypassApprovalGate) AskQuietLive(string, string) (hitl.AskQuiet, bool) {
	return hitl.AskQuiet{}, false
}

func (BypassApprovalGate) NoteAskQuietSuppressed(string, string) {}

func (BypassApprovalGate) ListAskQuiets(string) []hitl.AskQuiet { return nil }

func (BypassApprovalGate) RevokeAskQuiet(string) bool { return false }

func (BypassApprovalGate) RevokeAskQuietInstalledBy(string, string) bool { return false }

// ForgetSession is a no-op under bypass.
func (BypassApprovalGate) ForgetSession(string) {}

func (BypassApprovalGate) FindGrantByID(string) (hitl.ApprovalGrant, bool) {
	return hitl.ApprovalGrant{}, false
}

func (BypassApprovalGate) RestoreUnavailableSocketGrant(hitl.ApprovalGrant) bool { return false }

func (BypassApprovalGate) RetireSocketGrant(string, string, string) {}

func (BypassApprovalGate) HasOnceGrant(string) bool { return false }

func (BypassApprovalGate) ConsumeOnceGrant(string, func(hitl.ApprovalGrant) error) (hitl.ApprovalGrant, bool, error) {
	return hitl.ApprovalGrant{}, false, nil
}

func (BypassApprovalGate) ControlPlanePermit(confine.ControlPlaneInvocation, confine.ControlPlaneAccessBinding, string) *confine.ControlPlanePermit {
	return nil
}

func (BypassApprovalGate) ReleaseRun(string) {}

func (BypassApprovalGate) ReleaseOnceCategory(string, hitl.ApprovalGrantCategory) {}

func (BypassApprovalGate) Close() {}
