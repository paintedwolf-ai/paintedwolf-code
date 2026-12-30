package workeradmission

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Coordination checks the caller and the worker about to receive work.
// Temporary access to work still in progress cannot authorize a new round.
type Coordination struct {
	CallerProfile func(context.Context, string) (string, error)
	AgentProfile  func(string) (string, error)
	Allows        func(ctx context.Context, sessionID, profile string, worker bool) (allowed, known bool)
}

var ErrCoordinationUnavailable = errors.New("worker coordination authority unavailable")

func (g *Coordination) Check(ctx context.Context, tool, session, caller, agent string) error {
	if g == nil || g.Allows == nil || g.AgentProfile == nil || session == "" {
		return ErrCoordinationUnavailable
	}
	if caller == "" {
		if g.CallerProfile == nil {
			return ErrCoordinationUnavailable
		}
		profile, err := g.CallerProfile(ctx, session)
		if err != nil {
			return err
		}
		caller = profile
	}
	if err := g.require(ctx, tool, session, caller, ""); err != nil {
		return err
	}
	worker, err := g.AgentProfile(agent)
	if err != nil {
		return err
	}
	return g.require(ctx, tool, session, worker, agent)
}

func (g *Coordination) require(ctx context.Context, tool, session, profile, agent string) error {
	if profile == "" {
		return ErrCoordinationUnavailable
	}
	allowed, known := g.Allows(ctx, session, profile, agent != "")
	if !known {
		return ErrCoordinationUnavailable
	}
	if allowed {
		return nil
	}
	return &toolrejection.ToolReject{
		Code: policycode.CoordinationRecordsProfileRequired,
		Data: map[string]any{"tool": tool, "agent_type": agent, "records_profile": profile, "records_kind": string(recordrelations.CoordinationKind)},
	}
}
