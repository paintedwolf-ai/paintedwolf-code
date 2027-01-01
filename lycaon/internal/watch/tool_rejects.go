package watch

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// Reject maps a control failure; an unknown handle also states which
// watches the owner has open.
func Reject(ctx context.Context, store *Store, owner Owner, err error) error {
	var unknown *UnknownHandleError
	if errors.As(err, &unknown) {
		return unknownHandleReject(ctx, store, owner, unknown.Handle)
	}
	return mapToolReject(err)
}

func unknownHandleReject(ctx context.Context, store *Store, owner Owner, handle string) error {
	facts := map[string]any{"handle": handle}
	if open, err := ActionableHandles(ctx, store, owner); err == nil {
		facts = toolrejection.WithOpenHandles(facts, open)
	}
	return &toolrejection.ToolReject{Code: policycode.WatchHandleUnknown, Data: facts}
}

func ownerFromToolContext(tctx tools.ToolContext) Owner {
	return ScopeOwner(tctx.Identity.ProjectID, tctx.Identity.SessionID, tctx.Identity.WorkerJobID)
}

func authorityFromToolContext(tctx tools.ToolContext) Authority {
	var paths []string
	var grants []WatchRootGrant
	privateBranch := strings.TrimSpace(tctx.Source.WorkerBranchRoot) != "" || string(tctx.Source.ProjectSourceBranch) != ""
	for _, r := range nonOutsideRoots(tctx.Source.Roots) {
		p := strings.TrimSpace(r.Path)
		if p != "" {
			paths = append(paths, p)
		}
		branchID := string(tctx.Source.ProjectSourceBranch)
		if b, ok := tctx.Source.ProjectRootBranches[r.ID]; ok && string(b) != "" {
			branchID = string(b)
		}
		label := strings.TrimPrefix(strings.TrimSpace(r.Label), "@")
		if label == "" {
			label = strings.TrimSpace(r.ID)
		}
		grants = append(grants, WatchRootGrant{
			Label:         label,
			RootID:        strings.TrimSpace(r.ID),
			Path:          p,
			BranchID:      branchID,
			PrivateBranch: privateBranch || branchID != "",
		})
	}
	var ports []uint16
	if tctx.Local.LoopbackConnectGranted {
		ports = append(ports, tctx.Local.LoopbackConnectPorts...)
	}
	rootSession := strings.TrimSpace(tctx.Identity.ParentSessionID)
	if rootSession == "" {
		rootSession = strings.TrimSpace(tctx.Identity.SessionID)
	}
	return Authority{
		RootSessionID:   rootSession,
		ProjectDir:      strings.TrimSpace(tctx.ActiveRootPath()),
		WorkspaceID:     strings.TrimSpace(tctx.Source.ActiveRootID),
		RootPaths:       paths,
		Roots:           grants,
		LoopbackGranted: tctx.Local.LoopbackConnectGranted,
		LoopbackPorts:   ports,
	}
}

func mapToolReject(err error) error {
	if err == nil {
		return nil
	}
	var existing *toolrejection.ToolReject
	if errors.As(err, &existing) {
		return existing
	}
	var capErr *CapacityError
	if errors.As(err, &capErr) {
		handles := capErr.ReclaimableHandles
		if handles == nil {
			handles = []string{}
		}
		return &toolrejection.ToolReject{
			Code: policycode.WatchCapacityReached,
			Data: map[string]any{"watch_reclaimable_handles": handles, "reason": capErr.Error()},
		}
	}
	var termErr *TerminalError
	if errors.As(err, &termErr) {
		return &toolrejection.ToolReject{
			Code: policycode.WatchTerminal,
			Data: map[string]any{"handle": termErr.Handle},
		}
	}
	var valErr *ValidationError
	if errors.As(err, &valErr) {
		fields := valErr.InvalidFields()
		if fields == nil {
			fields = []string{}
		}
		return &toolrejection.ToolReject{
			Code: valErr.Code,
			Data: map[string]any{
				"field":                valErr.Field,
				"reason":               valErr.Message,
				"watch_invalid_fields": fields,
			},
		}
	}
	return err
}
