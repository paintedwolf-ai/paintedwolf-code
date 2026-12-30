package toolexecution

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func frameFixture(t *testing.T) (toolcontract.OperationInvocation, tools.ToolContext) {
	t.Helper()
	parent := toolcontract.OperationInvocation{Kind: toolcontract.ProgramChildInvocation, Identity: toolcontract.ExecutionIdentity{ProgramID: "program", NodeID: "unit", ExecutionID: "parent"}, ActorID: "host-person", SessionID: "session", Scope: toolcontract.OperationScope{Kind: toolcontract.ProjectOperationScope, ProjectID: "project", RootID: "root"}, SourceUnitID: "source", Span: toolcontract.SourceSpan{Line: 1, Column: 1}, CatalogDigest: toolcontract.LanguageCatalogDigest()}
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: "project", SessionID: "session", ToolCallID: "actual-model-call", Agent: "fixture"}, Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "root"}}
	return parent, tc
}

func TestProgramFramePreservesModelCallAndClearsChildAuthority(t *testing.T) {
	parent, tc := frameFixture(t)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "fixture"}}, stageMemory(t, 64<<20))
	testutil.FailErr(t, "capture program frame", err)
	t.Cleanup(frame.Close)
	child := parent
	child.Identity = toolcontract.ExecutionIdentity{ProgramID: "program", NodeID: "stage", ExecutionID: "child", ParentExecutionID: "parent"}
	tc.Execution.ProcessControl = true
	tc.Execution.HostExecution = true
	tc.Local.LocalListenGranted = true
	tc.Local.LoopbackConnectGranted = true
	tc.Local.OwnedLoopbackPorts = []uint16{8000}
	tc.Files.GrantedWriteRoots = []string{"fixture-grant"}
	tc.Effects.Out = &tools.ToolInvocationOut{}
	bound, err := frame.ChildContext(t.Context(), nativeDefinition(t, "read"), child, tc)
	testutil.FailErr(t, "bind child attribution", err)
	if bound.Invocation.ID != "child" || bound.Invocation.ToolCallID != "actual-model-call" || bound.Identity.ToolCallID != "actual-model-call" {
		t.Fatalf("child lost separate attribution: %+v", bound.Invocation)
	}
	if bound.Execution.ProcessControl || bound.Execution.HostExecution || bound.Local.LocalListenGranted || bound.Local.LoopbackConnectGranted || len(bound.Local.OwnedLoopbackPorts) > 0 || len(bound.Files.GrantedWriteRoots) > 0 || bound.Effects.Out != nil {
		t.Fatal("child inherited outer one-call authority or result sink")
	}
	if !tc.Execution.HostExecution || tc.Effects.Out == nil {
		t.Fatal("binding changed parent context")
	}
	if tc.EffectActionID() != "actual-model-call" {
		t.Fatal("retained action identity changed")
	}
	definition := nativeDefinition(t, "read")
	operation, err := toolcontract.BindOperation(definition, child, "cat", definition.Facts().Commands[0].Effects[0].Mode, nil)
	testutil.FailErr(t, "bind exact native identity", err)
	bound.Invocation.NativeOperation = &operation
	if bound.EffectActionID() != "child" || bound.Identity.ToolCallID != "actual-model-call" {
		t.Fatal("native effect identity conflated with initiating call")
	}
}

func TestProgramFrameRejectsChangedAttributionAndTrees(t *testing.T) {
	for _, change := range []string{"actor", "session", "program", "call", "root", "branch", "worker"} {
		t.Run(change, func(t *testing.T) {
			parent, tc := frameFixture(t)
			frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "fixture"}}, stageMemory(t, 64<<20))
			testutil.FailErr(t, "capture frame", err)
			t.Cleanup(frame.Close)
			child := parent
			child.Identity.ExecutionID = "child"
			child.Identity.ParentExecutionID = "parent"
			switch change {
			case "actor":
				child.ActorID = "other-person"
			case "session":
				child.SessionID = "other-session"
			case "program":
				child.Identity.ProgramID = "other-program"
			case "call":
				tc.Identity.ToolCallID = "other-call"
			case "root":
				tc.Source.Roots[0].Path = t.TempDir()
			case "branch":
				tc.Source.ProjectRootBranches = map[string]sourcebranch.ID{"root": "other-branch"}
			case "worker":
				tc.Source.WorkerBranchRoot = t.TempDir()
			}
			if _, err := frame.ChildContext(t.Context(), nativeDefinition(t, "read"), child, tc); err == nil {
				t.Fatal("changed frame admitted")
			}
		})
	}
	parent, tc := frameFixture(t)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "fixture"}}, stageMemory(t, 64<<20))
	testutil.FailErr(t, "capture frame", err)
	t.Cleanup(frame.Close)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := frame.ChildContext(ctx, nativeDefinition(t, "read"), parent, tc); err == nil {
		t.Fatal("cancelled child admitted")
	}
	if _, err := frame.ChildContext(t.Context(), toolcontract.OperationDefinition{}, parent, tc); err == nil {
		t.Fatal("missing operation admitted")
	}
	if _, err := (ProgramFrame{}).ChildContext(t.Context(), nativeDefinition(t, "read"), parent, tc); err == nil {
		t.Fatal("uncaptured frame admitted")
	}
}

// Exercise the dispatch entry, not just the frame validator: every rejected
// substitution must stop before preparation, recording, or the actual read door.
func TestNativeDispatchBindingSubstitutionsHaveNoEffects(t *testing.T) {
	for _, change := range []string{"authorized", "actor", "session", "program", "call", "root", "branch", "worker", "operation", "stage-execution", "zero-binding", "profile", "canceled", "closed-frame"} {
		t.Run(change, func(t *testing.T) {
			parent, tc := frameFixture(t)
			testutil.FailErr(t, "seed effect target", os.WriteFile(filepath.Join(tc.ActiveRootPath(), "input"), []byte("admitted bytes"), 0600))
			classes, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
			testutil.FailErr(t, "compile read profile", err)
			boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{ID: "fixture", CommandEffects: classes}})
			executor := NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), tools.NewDefaultRegistry(), "fixture")
			definition := nativeDefinition(t, "read")
			surface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{ProfileID: "fixture"}, []toolcontract.OperationDefinition{definition})
			testutil.FailErr(t, "freeze current surface", err)
			frameMemory := stageMemory(t, 64<<20)
			frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "cat input"}}, frameMemory)
			testutil.FailErr(t, "capture frame", err)
			t.Cleanup(frame.Close)
			child := parent
			child.Identity.ExecutionID, child.Identity.ParentExecutionID = "child", parent.Identity.ExecutionID
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch change {
			case "actor":
				child.ActorID = "different-person"
			case "session":
				child.SessionID = "different-session"
			case "program":
				child.Identity.ProgramID = "different-program"
			case "call":
				tc.Identity.ToolCallID = "different-call"
			case "root":
				tc.Source.Roots[0].Path = t.TempDir()
			case "branch":
				tc.Source.ProjectRootBranches = map[string]sourcebranch.ID{"root": "different-branch"}
			case "worker":
				tc.Source.WorkerBranchRoot = t.TempDir()
			case "profile":
				tc.Identity.Agent = "different-profile"
			case "canceled":
				cancel()
			case "closed-frame":
				frame.Close()
			}
			bound, err := toolcontract.BindOperation(definition, child, "cat", definition.Facts().Commands[0].Effects[0].Mode, nil)
			testutil.FailErr(t, "bind structurally valid operation", err)
			var output bytes.Buffer
			prepared, recorded, opened := false, false, false
			effect := NativeEffect{Operation: bound, Stage: toolcontract.ExecutionStage{ExecutionID: "child", OperationID: "read", Argv: []string{"cat", "input"}}, Arguments: map[string]any{"path": "input"}, Streams: commandprogram.Streams{Output: &output}}
			effect.PrepareReviewed = func(ctx context.Context, args map[string]any, actual tools.ToolContext) (PreparedNativeEffect, error) {
				prepared = true
				paths, err := projectpaths.NewProgramPaths(ctx, boundary, actual, ".")
				if err != nil {
					return PreparedNativeEffect{}, err
				}
				path, err := paths.Bind(ctx, args["path"].(string), false)
				if err != nil {
					return PreparedNativeEffect{}, err
				}
				return PreparedNativeEffect{Operation: bound, InvokeOwner: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					opened = true
					file, err := path.Open()
					if err != nil {
						return toolcontract.ProducerResult{}, err
					}
					defer file.Close()
					_, err = io.Copy(streams.Output, file)
					return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, err
				}}, nil
			}
			switch change {
			case "operation":
				effect.Stage.OperationID = "write"
			case "stage-execution":
				effect.Stage.ExecutionID = "different-execution"
			case "zero-binding":
				effect.Operation = toolcontract.BoundOperation{}
			}
			store := progresstest.New(t, parent.SessionID)
			progresstest.SeedRows(t, store, parent.SessionID, progress.RowSpec{Label: "Inspect"})
			observer := nativeStartFunc(func(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error {
				recorded = true
				return nil
			})
			memory := stageMemory(t, 64<<20)
			result, err := executor.InvokeNative(ctx, frame, surface, memory, nativeProgressFixture{store}, observer, effect, tc)
			frame.Close()
			if memory.InUse().State != 0 || frameMemory.InUse().State != 0 {
				t.Fatal("dispatch retained invocation or frame state")
			}
			if change == "authorized" {
				testutil.FailErr(t, "dispatch authorized read", err)
				if !prepared || !recorded || !opened || !result.OwnerInvoked || !result.Outcome().OutputPublishable() || output.String() != "admitted bytes" {
					t.Fatalf("positive effect door did not execute: prepared=%t recorded=%t opened=%t result=%+v output=%q", prepared, recorded, opened, result, output.String())
				}
			} else if err == nil || prepared || recorded || opened || result.OwnerInvoked || result.Outcome().OutputPublishable() || output.Len() != 0 {
				t.Fatalf("substituted binding reached effect: err=%v prepared=%t recorded=%t opened=%t result=%+v output=%q", err, prepared, recorded, opened, result, output.String())
			}
		})
	}
}

type staticWorkspaceInventory struct{ inv workspace.Inventory }

func (s staticWorkspaceInventory) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(s.inv)
}

func TestFreezeProgramFrameRootlessVirtualDatabaseAndScratchIdentity(t *testing.T) {
	ctx := t.Context()
	captureFrame := func(scope workspace.Scope) *workspace.Frame {
		dir := workspace.NewDirectory(filepath.Join(t.TempDir(), "db"), nil)
		t.Cleanup(func() { testutil.FailErr(t, "close workspace dir", dir.Close()) })
		f, err := dir.Capture(ctx, staticWorkspaceInventory{workspace.Inventory{Scope: scope}}, scope)
		testutil.FailErr(t, "capture workspace frame", err)
		return f
	}
	scope := workspace.Scope{Project: "project", Session: "session", Actor: "fixture"}
	dbFrame := captureFrame(scope)
	otherFrame := captureFrame(scope)

	parent, tc := frameFixture(t)
	scratch := t.TempDir()
	tc.Source.Roots = nil
	tc.Source.ActiveRootID = ""
	tc.Host.SessionScratchDir = scratch
	tc.Host.Databases = dbFrame
	parent.Scope.RootID = ""
	parent.Scope.BranchID = ""

	virtualDir := projectpaths.DatabaseDir(tc)
	lookalike := filepath.Join(t.TempDir(), "@"+dbFrame.Namespace())
	testutil.FailErr(t, "mkdir lookalike", os.MkdirAll(lookalike, 0o700))

	// 1. A real host directory ending in /@db must NOT satisfy the virtual database identity.
	badParent := parent
	badParent.Scope.Directory = lookalike
	if _, err := FreezeProgramFrame(ctx, badParent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "ls"}}, stageMemory(t, 64<<20)); err == nil {
		t.Fatalf("lookalike directory %q was accepted as virtual database dir", lookalike)
	}

	// 2. Exact canonical virtual database directory freezes and validates against the live binding.
	dbParent := parent
	dbParent.Scope.Directory = virtualDir
	frame, err := FreezeProgramFrame(ctx, dbParent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "ls"}}, stageMemory(t, 64<<20))
	testutil.FailErr(t, "freeze canonical virtual db frame", err)
	defer frame.Close()
	testutil.FailErr(t, "validateFeedbackScope on virtual db", validateFeedbackScope(frame.lifetime.facts, dbParent.Scope))

	// Swapping to a different live *workspace.Frame (even with the same namespace) must fail.
	swapped := tc
	swapped.Host.Databases = otherFrame
	if err := frame.validateScope(dbParent.Scope, swapped); err == nil {
		t.Fatal("validateScope accepted swapped live database frame")
	}

	// 3. No other directory stands in for a missing project folder.
	scratchParent := parent
	scratchParent.Scope.Directory = scratch
	if _, err := FreezeProgramFrame(ctx, scratchParent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "ls"}}, stageMemory(t, 64<<20)); err == nil {
		t.Fatal("a rootless frame froze in the session scratch directory")
	}

	// 4. With ResolveProtectedAttachment installed and zero visible roots:
	// both default scratch and explicit canonical virtual /@db freeze and validate feedback,
	// while a lookalike directory fails scratch containment.
	tc.Files.ResolveProtectedAttachment = func(_ context.Context, name string) (string, error) {
		path, _, err := projectpaths.ResolveProtectedAttachmentPath(nil, name, false)
		return path, err
	}
	scratchFrame, err := FreezeProgramFrame(ctx, scratchParent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "ls"}}, stageMemory(t, 64<<20))
	testutil.FailErr(t, "freeze rootless scratch frame with resolver", err)
	defer scratchFrame.Close()
	testutil.FailErr(t, "validateFeedbackScope on rootless scratch", validateFeedbackScope(scratchFrame.lifetime.facts, scratchParent.Scope))

	explicitDBFrame, err := FreezeProgramFrame(ctx, dbParent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "ls", "cwd": "$db"}}, stageMemory(t, 64<<20))
	testutil.FailErr(t, "freeze explicit virtual db frame with resolver", err)
	defer explicitDBFrame.Close()
	testutil.FailErr(t, "validateFeedbackScope on explicit virtual db with resolver", validateFeedbackScope(explicitDBFrame.lifetime.facts, dbParent.Scope))

	if _, err := FreezeProgramFrame(ctx, badParent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "ls", "cwd": lookalike}}, stageMemory(t, 64<<20)); err == nil {
		t.Fatalf("lookalike directory %q bypassed scratch containment with resolver", lookalike)
	}
}
