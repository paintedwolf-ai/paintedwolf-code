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
		WriteRules:           LaunchWriteRules(tctx),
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

// LaunchWriteRules is what the current rules keep a program started for this
// call from changing. A program declared to write nothing is asked about
// nothing and held to that.
func LaunchWriteRules(tctx ToolContext) confine.WriteRules {
	var out confine.WriteRules
	for _, read := range []func() confine.WriteRules{tctx.Effects.ProjectWriteRules, tctx.Effects.ApprovalWriteRules} {
		if read != nil {
			out = out.Merge(read())
		}
	}
	if tctx.Execution.DeclaredReadOnly {
		return out.Unasked()
	}
	return out
}

// RulesHold compares what a started process may change with the rules as they
// are when it is asked.
func RulesHold(tctx ToolContext, started *confine.Confinement) func() bool {
	held := LaunchWriteRules(tctx)
	if started != nil {
		held = started.WriteRules
	}
	return func() bool { return held.Admits(LaunchWriteRules(tctx)) }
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
