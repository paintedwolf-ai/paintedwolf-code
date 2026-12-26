package toolprofiles

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// CommandAuthority delegates to the executor's profile boundary, retaining its
// invocation snapshot and worker overlays rather than inventing another map.
func (p *ProfilePolicyEngine) CommandAuthority(ctx context.Context, profileID string) (sandbox.CommandAuthority, error) {
	if p == nil {
		return sandbox.CommandAuthority{}, fmt.Errorf("command profile policy required")
	}
	source, ok := p.boundary.(interface {
		CommandAuthority(context.Context, string) (sandbox.CommandAuthority, error)
	})
	if !ok {
		return sandbox.CommandAuthority{}, fmt.Errorf("profile boundary has no command authority contract")
	}
	return source.CommandAuthority(ctx, profileID)
}

// RecordsReach is the profile's records reach under the denied and asked kinds.
func (p *ProfilePolicyEngine) RecordsReach(
	ctx context.Context,
	sessionID, profileID string,
	scope recordrelations.CommandScope,
	denied, asked map[recordrelations.Kind]bool,
	topology recordrelations.Topology,
) (recordrelations.Reach, bool) {
	if p == nil {
		return recordrelations.Reach{}, false
	}
	source, ok := p.boundary.(interface {
		RecordsReach(context.Context, string, string, recordrelations.CommandScope, map[recordrelations.Kind]bool, map[recordrelations.Kind]bool, recordrelations.Topology) (recordrelations.Reach, bool)
	})
	if !ok {
		return recordrelations.Reach{}, false
	}
	return source.RecordsReach(ctx, sessionID, profileID, scope, denied, asked, topology)
}

// TurnRecordsReach withholds host records: a profile alone names no approval rules.
func (p *ProfilePolicyEngine) TurnRecordsReach(context.Context, string, recordrelations.CommandScope, hitl.ActionScope, recordrelations.Topology) (recordrelations.Reach, error) {
	return recordrelations.Reach{}, recordrelations.ErrUnavailable
}

// FreezeCommandProfile captures the same complete effective profile for effect
// declarations and operation visibility, including session worker overlays.
func (p *ProfilePolicyEngine) FreezeCommandProfile(ctx context.Context, profileID string) (context.Context, sandbox.CommandAuthority, error) {
	if p == nil {
		return ctx, sandbox.CommandAuthority{}, fmt.Errorf("command profile policy required")
	}
	snapshots, ok := p.boundary.(interface {
		WithToolProfileSnapshot(context.Context, string) (context.Context, error)
	})
	if !ok {
		return ctx, sandbox.CommandAuthority{}, fmt.Errorf("command profile snapshot boundary required")
	}
	frozen, err := snapshots.WithToolProfileSnapshot(ctx, profileID)
	if err != nil {
		return ctx, sandbox.CommandAuthority{}, err
	}
	authority, err := p.CommandAuthority(frozen, profileID)
	return frozen, authority, err
}

// CommandOperationAllowed retains host and profile exclusions for a native
// binding while its standalone structured schema may be absent.
func (p *ProfilePolicyEngine) CommandOperationAllowed(ctx context.Context, profileID, identity, command string) (bool, error) {
	if p == nil {
		return false, fmt.Errorf("command profile policy required")
	}
	if denied, _ := p.runtimeDenied(identity); denied {
		return false, nil
	}
	if command != "" {
		if ids, err := toolcontract.CommandPolicyIdentities(command); err == nil {
			for candidate := range ids.All {
				if denied, _ := p.runtimeDenied(candidate); denied {
					return false, nil
				}
			}
		}
	}
	boundary, ok := p.boundary.(interface {
		CommandOperationAllowed(context.Context, string, string, string) (bool, error)
	})
	if !ok {
		return false, fmt.Errorf("native operation profile boundary required")
	}
	return boundary.CommandOperationAllowed(ctx, profileID, identity, command)
}
