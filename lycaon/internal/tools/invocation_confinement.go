package tools

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
)

func UniqueRoots(in []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in))
	for _, root := range in {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		if _, ok := seen[root]; ok {
			continue
		}
		seen[root] = struct{}{}
		out = append(out, root)
	}
	return out
}

func ActionConfineInputsForContext(tctx ToolContext, overlayWriteRoots []string) hitl.ActionConfineInputs {
	var readDenyPaths []string
	writeLeg := strings.TrimSpace(tctx.Source.WorkerBranchRoot) != ""
	if writeLeg || strings.TrimSpace(tctx.Identity.WorkerJobID) != "" {
		readDenyPaths = append(readDenyPaths, confine.WorkerReadDenyRoots(writeLeg)...)
	}
	if writeLeg {
		readDenyPaths = append(readDenyPaths, tctx.Source.WorkerSourceRoots...)
	}
	overlayReadPaths := tctx.Files.SessionReadPaths
	if tctx.Files.PackageExecution != nil {
		readDenyPaths = append(readDenyPaths, tctx.Files.PackageExecution.SensitiveReads...)
		// Package actions use only the read access explicitly requested for this invocation.
		overlayReadPaths = tctx.Files.PackageExecution.ApprovedReadPaths
	}
	var view confine.ViewBoundary
	if tctx.Source.WorkerViewBoundary != nil {
		view = tctx.Source.WorkerViewBoundary()
	}
	return hitl.ActionConfineInputs{
		ProcessControl: tctx.Execution.ProcessControl, CredentialStore: tctx.Execution.CredentialStore, HostExecution: tctx.Execution.HostExecution,
		View:                 view,
		ProjectID:            tctx.Identity.ProjectID,
		Roots:                ConfineRootsForAction(tctx),
		ReadOnlyProject:      tctx.Source.ReadOnly,
		SessionScratchRoot:   tctx.Host.SessionScratchDir,
		SessionOutputRoot:    tctx.Host.SessionOutputDir,
		OverlayWriteRoots:    overlayWriteRoots,
		PathGrants:           slices.Clone(tctx.Files.PathGrants),
		ApprovedAccess:       slices.Clone(tctx.Files.ApprovedFileAccess),
		PersonalPlaces:       tctx.Files.PersonalPlaces,
		PathRules:            tctx.Files.PathRules,
		PolicyWriteGrants:    tctx.Files.PolicyWriteGrants,
		ControlPlanePermits:  tctx.Files.ControlPlanePermits,
		OverlayReadPaths:     overlayReadPaths,
		ReadDenyPaths:        readDenyPaths,
		ReadRoots:            ConfineReadRootsForAction(tctx),
		SocketGrants:         tctx.Socket.SocketGrants,
		SocksProxyEnv:        tctx.Local.SocksProxyEnv,
		DirectIP:             tctx.Direct.DirectIPRequested,
		DirectIPDeclared:     tctx.Direct.DirectIPDeclared,
		LocalListen:          tctx.Local.LocalListenGranted,
		LocalListenPorts:     tctx.Local.LocalListenPorts,
		LoopbackConnect:      tctx.Local.LoopbackConnectGranted,
		LoopbackConnectPorts: tctx.Local.LoopbackConnectPorts,
	}
}

type SessionListenGrant func(ctx context.Context, sessionID, parentSessionID string) (bool, []uint16)
type SessionLoopbackGrant func(ctx context.Context, sessionID, parentSessionID string) (bool, []uint16)

func branchFolders(tc ToolContext) sandbox.BranchFolders {
	if strings.TrimSpace(tc.Source.WorkerBranchRoot) == "" || len(tc.Source.Roots) <= 1 {
		return nil
	}
	folders := make(sandbox.BranchFolders, len(tc.Source.Roots))
	for _, root := range tc.Source.Roots {
		if dir, err := projectroot.BranchDirForID(root.ID); err == nil {
			folders[dir] = struct{}{}
		}
	}
	return folders
}

// SandboxScopeContext attaches the actor, its scope template tokens and the
// layout of a worker's branch for path-scope checks.
func SandboxScopeContext(ctx context.Context, tc ToolContext) context.Context {
	ctx = sandbox.WithActorScope(ctx, tc.Identity.SessionID, tc.ProfileID(), tc.Identity.WorkerJobID)
	ctx = sandbox.WithBranchFolders(ctx, branchFolders(tc))
	if len(tc.Turn.TurnWritePinGlobs) > 0 {
		pin := sandbox.TurnWritePin{Globs: append([]string(nil), tc.Turn.TurnWritePinGlobs...)}
		for _, root := range tc.Source.Roots {
			if root.ID == tc.Turn.TurnWritePinRootID {
				pin.RootPath = root.Path
				break
			}
		}
		// An unresolved root leaves RootPath empty, which denies all writes.
		ctx = sandbox.WithTurnWritePin(ctx, pin)
	}
	return ctx
}
