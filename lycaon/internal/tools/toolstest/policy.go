package toolstest

import (
	"context"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// OpenPolicy admits every tool and every command effect, for tests of what an
// executor decides beside the profile.
type OpenPolicy struct{}

// Evaluate admits every call.
func (OpenPolicy) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{Allowed: true}, nil
}

// FreezeCommandProfile admits every command effect.
func (OpenPolicy) FreezeCommandProfile(ctx context.Context, _ string) (context.Context, toolcontract.CommandEffects, error) {
	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress)
	return ctx, effects, err
}
