package tools

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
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
	var readDenyNames confine.ReadDenyNames
	if tctx.Files.PackageExecution != nil {
		readDenyPaths = append(readDenyPaths, tctx.Files.PackageExecution.SensitiveReads...)
		readDenyNames = confine.ReadDenyNames{Below: projectFolders(tctx), Names: tctx.Files.PackageExecution.SensitiveNames, Public: tctx.Files.PackageExecution.PublicFiles}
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
		PathGrants:           append(slices.Clone(tctx.Files.PathGrants), tctx.Files.ApprovedFileAccess...),
		PolicyWriteGrants:    tctx.Files.PolicyWriteGrants,
		ControlPlanePermits:  tctx.Files.ControlPlanePermits,
		OverlayReadPaths:     overlayReadPaths,
		ReadDenyPaths:        readDenyPaths,
		ReadDenyNames:        readDenyNames,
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

// projectFolders lists every folder of the project this action can read,
// whether or not it may write there.
func projectFolders(tctx ToolContext) []string {
	out := append(ConfineRootsForAction(tctx), tctx.ActiveRootPath())
	for _, root := range tctx.Source.Roots {
		out = append(out, root.Path)
	}
	return UniqueRoots(out)
}

type SessionListenGrant func(ctx context.Context, sessionID, parentSessionID string) (bool, []uint16)
type SessionLoopbackGrant func(ctx context.Context, sessionID, parentSessionID string) (bool, []uint16)

// SandboxScopeContext attaches session id and scope template tokens for path-scope checks.
func SandboxScopeContext(ctx context.Context, tc ToolContext) context.Context {
	ctx = sandbox.WithSessionID(ctx, tc.Identity.SessionID)
	ctx = sandbox.WithScopeTokens(ctx, sandbox.ScopeTokens{
		Self: tc.Identity.Agent,
		Job:  tc.Identity.WorkerJobID,
	})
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
