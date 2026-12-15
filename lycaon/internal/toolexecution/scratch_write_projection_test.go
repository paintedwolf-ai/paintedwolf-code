package toolexecution

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
)

type failingFreezePolicy struct {
	freezeErr    error
	broadEffects toolcontract.CommandEffects
	denyResult   bool
	denyErr      error
}

func (f failingFreezePolicy) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{Allowed: true}, nil
}

func (f failingFreezePolicy) CommandEffects(context.Context, string) (toolcontract.CommandEffects, error) {
	return f.broadEffects, nil
}

func (f failingFreezePolicy) FreezeCommandProfile(ctx context.Context, _ string) (context.Context, toolcontract.CommandEffects, error) {
	if f.freezeErr != nil {
		return ctx, 0, f.freezeErr
	}
	return ctx, f.broadEffects, nil
}

func (f failingFreezePolicy) ExplicitToolDenied(context.Context, string, string) (bool, error) {
	return f.denyResult, f.denyErr
}

type barePolicyOnly struct{}

func (barePolicyOnly) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{Allowed: true}, nil
}

func TestMetadataProfileScratchWriteAllowed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	ro, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	if err != nil {
		t.Fatalf("NewCommandEffects(read_only): %v", err)
	}
	rw, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	if err != nil {
		t.Fatalf("NewCommandEffects(read_only, mutation): %v", err)
	}

	profiles := []sandbox.ToolProfile{
		{ID: "explore_readonly", CommandEffects: ro, DenyTools: []string{"write"}},
		{ID: "mutation_write_denied", CommandEffects: rw, DenyTools: []string{"write"}},
		{ID: "implement", CommandEffects: rw},
		{ID: "coordinator", CommandEffects: rw},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	policy := toolprofiles.NewProfilePolicyEngine(boundary)
	exec := NewExecutor(policy, tools.NewDefaultRegistry(), toolprofiles.DefaultToolProfileID)

	cases := []struct {
		name   string
		filter platform.ToolFilter
		want   bool
	}{
		{name: "explore_readonly denied", filter: platform.ToolFilter{ProfileID: "explore_readonly"}, want: false},
		{name: "mutation profile with explicit write deny denied", filter: platform.ToolFilter{ProfileID: "mutation_write_denied"}, want: false},
		{name: "coordinator implement_routing denied", filter: platform.ToolFilter{ProfileID: "coordinator", SurfaceID: "implement_routing"}, want: false},
		{name: "coordinator missing surface fails closed", filter: platform.ToolFilter{ProfileID: "coordinator"}, want: false},
		{name: "coordinator implement_investigate allowed", filter: platform.ToolFilter{ProfileID: "coordinator", SurfaceID: "implement_investigate"}, want: true},
		{name: "implement allowed", filter: platform.ToolFilter{ProfileID: "implement"}, want: true},
		{name: "unknown surface fails closed", filter: platform.ToolFilter{ProfileID: "coordinator", SurfaceID: "unknown_surface"}, want: false},
		{name: "unknown profile fails closed", filter: platform.ToolFilter{ProfileID: "nonexistent"}, want: false},
		{name: "empty profile fails closed", filter: platform.ToolFilter{ProfileID: ""}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := exec.Metadata.ProfileScratchWriteAllowed(ctx, tc.filter); got != tc.want {
				t.Fatalf("ProfileScratchWriteAllowed(%+v) = %t, want %t", tc.filter, got, tc.want)
			}
		})
	}

	// FreezeCommandProfile error must fail closed and NEVER fall back to broader CommandEffects.
	errExec := NewExecutor(failingFreezePolicy{freezeErr: errors.New("freeze failed"), broadEffects: rw}, tools.NewDefaultRegistry(), toolprofiles.DefaultToolProfileID)
	if errExec.Metadata.ProfileScratchWriteAllowed(ctx, platform.ToolFilter{ProfileID: "implement"}) {
		t.Fatal("FreezeCommandProfile error must fail closed without falling back to CommandEffects")
	}

	// ExplicitToolDenied error must fail closed.
	denyErrExec := NewExecutor(failingFreezePolicy{broadEffects: rw, denyErr: errors.New("deny check failed")}, tools.NewDefaultRegistry(), toolprofiles.DefaultToolProfileID)
	if denyErrExec.Metadata.ProfileScratchWriteAllowed(ctx, platform.ToolFilter{ProfileID: "implement"}) {
		t.Fatal("ExplicitToolDenied error must fail closed")
	}

	// Policy lacking FreezeCommandProfile / ExplicitToolDenied must fail closed.
	bareExec := NewExecutor(barePolicyOnly{}, tools.NewDefaultRegistry(), toolprofiles.DefaultToolProfileID)
	if bareExec.Metadata.ProfileScratchWriteAllowed(ctx, platform.ToolFilter{ProfileID: "implement"}) {
		t.Fatal("policy without FreezeCommandProfile must fail closed")
	}
}
