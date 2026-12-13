// Package isolation defines the closed outcome vocabulary for agent isolation.
package isolation

import "github.com/lycaon/lycaon/internal/policycode"

// Disposition distinguishes observations from isolation stop conditions.
type Disposition string

const (
	// DispositionObservation reports an effect after a command has run.
	DispositionObservation Disposition = "observation"
	// DispositionRetry allows a corrected invocation to reach approval.
	DispositionRetry Disposition = "retry"
	// DispositionHumanDecision means the person declined the exact authority.
	DispositionHumanDecision Disposition = "human_decision"
	// DispositionControlPlane is the sole system-terminal authorization outcome.
	DispositionControlPlane Disposition = "control_plane"
)

// Outcome binds an agent-public code to its authorization disposition.
type Outcome struct {
	Code        policycode.Code
	Disposition Disposition
}

// Retryable reports whether a corrected invocation may retry.
func (o Outcome) Retryable() bool {
	return o.Disposition == DispositionRetry
}

// PathDenialCause classifies why a preflight refused path or local-network authority.
type PathDenialCause string

const (
	PathDenialNone               PathDenialCause = ""
	PathDenialUserDeclined       PathDenialCause = "user_declined"
	PathDenialPriorUserDeclined  PathDenialCause = "prior_user_declined"
	PathDenialNonHumanRejected   PathDenialCause = "nonhuman_rejected"
	PathDenialApprovalRule       PathDenialCause = "approval_rule"
	PathDenialControlPlanePolicy PathDenialCause = "control_plane_policy"
	PathDenialPathTooLong        PathDenialCause = "path_too_long"
)

var outcomes = [...]Outcome{
	{policycode.SandboxExecutionBoundaryUnavailable, DispositionRetry},
	{policycode.SandboxExecutionCapabilityDenied, DispositionHumanDecision},
	{policycode.SandboxExecutionAuthorizationChanged, DispositionRetry},
	{policycode.SandboxApprovalUnavailable, DispositionRetry},
	{policycode.SandboxBoundaryRefused, DispositionRetry},
	{policycode.SandboxCapabilityRequestInvalid, DispositionRetry},
	{policycode.SandboxControlPlaneDenied, DispositionControlPlane},
	{policycode.SandboxTerminalOperationRefused, DispositionRetry},
	{policycode.SandboxTerminalPathRefused, DispositionControlPlane},
	{policycode.SandboxDirectIpDenied, DispositionHumanDecision},
	{policycode.SandboxDirectIpAuthorizationChanged, DispositionRetry},
	{policycode.SandboxDirectIpRequestInvalid, DispositionRetry},
	{policycode.SandboxLocalListenDenied, DispositionHumanDecision},
	{policycode.SandboxLocalListenRequestInvalid, DispositionRetry},
	{policycode.SandboxLocalNetworkDenied, DispositionHumanDecision},
	{policycode.SandboxLoopbackConnectDenied, DispositionHumanDecision},
	{policycode.SandboxLoopbackConnectRequestInvalid, DispositionRetry},
	{policycode.SandboxReadPathDenied, DispositionHumanDecision},
	{policycode.SandboxPathTooLong, DispositionRetry},
	{policycode.SandboxSocketPathDenied, DispositionHumanDecision},
	{policycode.SandboxSocketPathChanged, DispositionRetry},
	{policycode.SandboxSocketPermitRequired, DispositionRetry},
	{policycode.SandboxSocketPathInvalid, DispositionRetry},
	{policycode.SandboxSocketPathLimit, DispositionRetry},
	{policycode.SandboxSocketPathNotFound, DispositionRetry},
	{policycode.SandboxSocketPathNotSocket, DispositionRetry},
	{policycode.SandboxSocketPathRefused, DispositionRetry},
	{policycode.SandboxSocksProxyInvalid, DispositionRetry},
	{policycode.SandboxTryCredentialStore, DispositionRetry},
	{policycode.SandboxTryCapabilities, DispositionRetry},
	{policycode.SandboxTryHostExecution, DispositionRetry},
	{policycode.SandboxTryLocalNetwork, DispositionRetry},
	{policycode.SandboxTryLoopbackConnect, DispositionRetry},
	{policycode.SandboxTryProcessControl, DispositionRetry},
	{policycode.SandboxTryReadPath, DispositionRetry},
	{policycode.SandboxTrySocketPath, DispositionRetry},
	{policycode.SandboxTryWriteRoot, DispositionRetry},
	{policycode.SandboxWriteRootDenied, DispositionHumanDecision},
	{policycode.SandboxWorktreeBehindIndex, DispositionRetry},
	{policycode.RemotePackageExecutionCapabilityDenied, DispositionRetry},
	{policycode.RemotePackageExecutionDestinationDenied, DispositionRetry},
	{policycode.RemotePackageExecutionRequiresFreshBoundary, DispositionRetry},
	{policycode.SshHostKeyChanged, DispositionRetry},
	{policycode.SshHostKeyUnverified, DispositionRetry},
	{policycode.SshAgentIdentitiesRequested, DispositionRetry},
	{policycode.SshAgentUnavailable, DispositionRetry},
	{policycode.SshRemoteAuthRejected, DispositionRetry},
}

// Outcomes returns the closed isolation outcome inventory.
func Outcomes() []Outcome {
	return append([]Outcome(nil), outcomes[:]...)
}

// Lookup returns the registered disposition for code.
func Lookup(code string) (Outcome, bool) {
	for _, outcome := range outcomes {
		if outcome.Code.String() == code {
			return outcome, true
		}
	}
	return Outcome{}, false
}

// LookupRejection excludes observations from failure and receipt classification.
func LookupRejection(code string) (Outcome, bool) {
	outcome, ok := Lookup(code)
	if outcome.Disposition == DispositionObservation {
		return Outcome{}, false
	}
	return outcome, ok
}
