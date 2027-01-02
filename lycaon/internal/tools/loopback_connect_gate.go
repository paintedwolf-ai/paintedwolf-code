package tools

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
)

// LoopbackConnectAsk is the input for a chat-scoped approval to connect to a
// TCP or UDP service on this machine.
type LoopbackConnectAsk struct {
	ReviewExecutionID string
	SecretPermission  *hitl.SecretPermission
	SessionID         string
	ParentSessionID   string
	ProjectID         string
	ToolCallID        string
	ProjectDir        string
	ToolName          string
	Command           string
	// Ports narrows local destination ports; empty asks for any.
	Ports []uint16
	// DeniedLoopbackPorts are loopback ports the call's confinement denies
	// regardless of any grant (such as mounted view listeners).
	DeniedLoopbackPorts []uint16
}

// LoopbackConnectResult is the resolved local client authority.
type LoopbackConnectResult struct {
	// InvocationOnly records selection of the single-invocation port option.
	InvocationOnly bool
	SecretApproved bool
	Raised         bool
	Authorized     bool
	// RequiresOwnedListener permits only mediated, live exact-listener checks; it is not a raw port grant.
	RequiresOwnedListener bool
	Denied                bool
	// DenialCause and ApprovalResolvedBy classify a denial; see isolation.PathDenialCause.
	DenialCause        isolation.PathDenialCause
	ApprovalResolvedBy string
	Ports              []uint16
	UserGuidance       string
}

// LoopbackConnectGate raises a local-service checkpoint and exposes its chat lease.
type LoopbackConnectGate interface {
	Await(context.Context, LoopbackConnectAsk) (LoopbackConnectResult, error)
	SessionLoopbackGrant(context.Context, string, string) (bool, []uint16)
}

// InvocationPortReviews keeps explicit, single-port approvals for one guest execution.
type InvocationPortReviews struct {
	ExecutionID string
	mu          sync.Mutex
	approved    map[uint16]bool
}

func (r *InvocationPortReviews) Await(ctx context.Context, gate LoopbackConnectGate, ask LoopbackConnectAsk) (LoopbackConnectResult, error) {
	if r == nil || len(ask.Ports) != 1 {
		return gate.Await(ctx, ask)
	}
	ask.ReviewExecutionID = r.ExecutionID
	port := ask.Ports[0]
	r.mu.Lock()
	defer r.mu.Unlock()
	// The invocation remembers only local port access. Secret approval belongs
	// to the request whose release was reviewed on the compound card.
	if r.approved[port] {
		return LoopbackConnectResult{Authorized: true, Ports: []uint16{port}}, nil
	}
	result, err := gate.Await(ctx, ask)
	if err == nil && result.Authorized && result.InvocationOnly {
		if r.approved == nil {
			r.approved = make(map[uint16]bool)
		}
		r.approved[port] = true
	}
	return result, err
}
