package hostrelations

import (
	"context"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type sandbox struct {
	roots   []confine.SandboxRoot
	bounded bool
}

func (s *Source) sandboxRoots(ctx context.Context, req recordrelations.Request) ([]recordrelations.SandboxRootsRow, []recordrelations.Incomplete, error) {
	held, err := s.roots.read(ctx, func(ctx context.Context) (sandbox, error) {
		roots, bounded := s.Roots(ctx)
		return sandbox{roots: roots, bounded: bounded}, ctx.Err()
	})
	if err != nil {
		return nil, nil, err
	}
	gaps := missing{req: req}
	if !held.bounded {
		gaps.add("sandbox_roots", 1)
	}
	rows := make([]recordrelations.SandboxRootsRow, 0, len(held.roots))
	for _, root := range held.roots {
		rows = append(rows, recordrelations.SandboxRootsRow{Path: root.Path, Access: string(root.Access), Source: string(root.Source)})
	}
	return rows, gaps.found, nil
}

func (s *Source) capabilityGrants(ctx context.Context, _ recordrelations.Request) ([]recordrelations.GrantsRow, []recordrelations.Incomplete, error) {
	standings, err := s.grants.read(ctx, s.Grants)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]recordrelations.GrantsRow, 0, len(standings))
	for _, standing := range standings {
		row := recordrelations.GrantsRow{
			Name: standing.Field, State: string(standing.State),
			Scope: known(string(standing.Scope), standing.State == capabilitygrants.StateGranted),
		}
		if standing.AskRequired != nil {
			row.AskRequired = new(flag(*standing.AskRequired))
		}
		rows = append(rows, row)
	}
	return rows, nil, nil
}

// hostResources names what the host offers. Targets, sockets and state
// directories stay with the host.
func (s *Source) hostResources(ctx context.Context, _ recordrelations.Request) ([]recordrelations.HostResourcesRow, []recordrelations.Incomplete, error) {
	snapshot, err := s.resources.read(ctx, s.Resources)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]recordrelations.HostResourcesRow, 0, len(snapshot.Resources))
	for _, state := range snapshot.Resources {
		mode, needs := route(state.Connections)
		rows = append(rows, recordrelations.HostResourcesRow{
			Id: state.ID, Kind: state.Family, Name: state.Label, Status: string(state.Status),
			HostSupport: string(state.HostSupport), ConnectionMode: string(mode), AccessPolicy: string(state.Access),
			RequiredGrant: known(needs.RequestField(), needs != 0),
		})
	}
	return rows, nil, nil
}

// route is the connection a resource is reached by and the capability it
// needs, taking the one that widens the sandbox when there are several.
func route(connections []hostresources.Connection) (hostresources.ConnectionMode, toolcontract.Capability) {
	mode := hostresources.ConnectionNone
	for i, connection := range connections {
		if _, widens := connection.Mode.ElevatedAccessEffect(); widens {
			return connection.Mode, toolcontract.CapabilityHostResource
		}
		if connection.Mode == hostresources.ConnectionCredentialStore {
			return connection.Mode, toolcontract.CapabilityCredentialStore
		}
		if i == 0 {
			mode = connection.Mode
		}
	}
	return mode, 0
}
