package session

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
)

func TestBrokersAskNoQuestionWhoseYesCannotHelp(t *testing.T) {
	t.Parallel()
	strict := func(string) gate.Posture { return gate.PostureStrict }
	projectDir := t.TempDir()

	t.Run("one-use temp write asks no card and carries typed reason", func(t *testing.T) {
		t.Parallel()
		s := newDenialInvariantStores(t)
		b := &WriteRootCheckpointBroker{
			Authority: settings.BypassApprovalGate{}, Checkpoints: s.checkpoints, Store: s.store.Sessions,
			Runtime: s.write, ReadRuntime: s.read, Posture: strict,
		}
		res, err := b.Authorize(s.ctx, command.SandboxWriteRootAsk{
			SessionID: s.invokingSession, ToolCallID: "call-write-1", ProjectDir: projectDir,
			ProposedWriteRoot: "/private/var/folders/0k/x/T/TemporaryItems/NSIRD_compiler_abc123",
		})
		testutil.FailErr(t, "Authorize one-use temp write", err)
		if res.Authorized || !res.Denied || res.Raised || res.DenialCause != isolation.PathDenialOneUseTempPath || s.checkpoints.asks != 0 {
			t.Fatalf("one-use temp write outcome = %+v (asks=%d), want denied with PathDenialOneUseTempPath and 0 cards", res, s.checkpoints.asks)
		}
	})

	t.Run("one-use temp read asks no card and carries typed reason", func(t *testing.T) {
		t.Parallel()
		s := newDenialInvariantStores(t)
		b := &WriteRootCheckpointBroker{
			Authority: settings.BypassApprovalGate{}, Checkpoints: s.checkpoints, Store: s.store.Sessions,
			Runtime: s.write, ReadRuntime: s.read, Posture: strict,
		}
		oneUse := "/private/var/folders/0k/x/T/TemporaryItems/NSIRD_python_xyz789"
		res, err := b.AuthorizeRead(s.ctx, command.SandboxReadPathAsk{
			SessionID: s.invokingSession, ToolCallID: "call-read-1", ProjectDir: projectDir,
			ProposedReadPath: oneUse, ReadDenyPaths: []string{filepath.Dir(oneUse)},
		})
		testutil.FailErr(t, "AuthorizeRead one-use temp read", err)
		if res.Authorized || !res.Denied || res.Raised || res.DenialCause != isolation.PathDenialOneUseTempPath || s.checkpoints.asks != 0 {
			t.Fatalf("one-use temp read outcome = %+v (asks=%d), want denied with PathDenialOneUseTempPath and 0 cards", res, s.checkpoints.asks)
		}
	})

	t.Run("file ending in (deleted) is not refused by name alone", func(t *testing.T) {
		t.Parallel()
		s := newDenialInvariantStores(t)
		b := &WriteRootCheckpointBroker{
			Authority: settings.BypassApprovalGate{}, Checkpoints: s.checkpoints, Store: s.store.Sessions,
			Runtime: s.write, ReadRuntime: s.read, Posture: strict,
		}
		outside := filepath.Join(t.TempDir(), "notes (deleted)")
		res, err := b.Authorize(s.ctx, command.SandboxWriteRootAsk{
			SessionID: s.invokingSession, ToolCallID: "call-write-deleted-name", ProjectDir: projectDir,
			ProposedWriteRoot: outside,
		})
		testutil.FailErr(t, "Authorize file ending in (deleted)", err)
		if s.checkpoints.asks != 1 || res.DenialCause == isolation.PathDenialOneUseTempPath {
			t.Fatalf("file ending in (deleted) outcome = %+v (asks=%d), want normal ask card (asks=1)", res, s.checkpoints.asks)
		}
	})

	t.Run("boundary-denied loopback port through real executor asks no card", func(t *testing.T) {
		t.Parallel()
		s := newDenialInvariantStores(t)
		broker := &LocalNetworkCheckpointBroker{
			Checkpoints: s.checkpoints, Store: s.store.Sessions, Listen: s.listen, Loopback: s.loopback,
			Provenance: denialInvariantProvenance{}, Posture: strict,
		}
		reg := toolstest.NewRegistry()
		reg.Register(tools.ToolFunc{
			Def: tools.Definition{Name: "command"},
			Fn:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		})
		exec := toolexecution.NewExecutor(reg, nil, "implement")
		exec.Capabilities.SetLoopbackConnectGate(broker.LoopbackGate())
		exec.Capabilities.SetLocalNetworkGate(broker)
		exec.Capabilities.SetLocalListenGate(broker.ListenGate())

		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				SessionID: s.invokingSession, ToolCallID: "call-net-1", Agent: "implement",
			},
			Invocation: tools.InvocationMetadata{
				ToolName: "command",
				Contract: toolcontract.Contract{
					Capabilities: toolcontract.CapabilityLocalListen | toolcontract.CapabilityLoopbackConnect,
				},
			},
			Source: tools.SourceBinding{
				ProjectDir: projectDir,
				WorkerViewBoundary: func() confine.ViewBoundary {
					return confine.ViewBoundary{DeniedLoopbackPorts: []uint16{2049}}
				},
			},
		}

		// Connect-only via ReviewHTTPPort -> real reviewLoopbackPorts -> real broker.
		if _, err := exec.Capabilities.ReviewHTTPPort(s.ctx, tc, map[string]any{"url": "http://127.0.0.1:2049/"}, 2049); err == nil {
			t.Fatal("ReviewHTTPPort allowed a boundary-denied loopback port")
		}
		if s.checkpoints.asks != 0 {
			t.Fatalf("ReviewHTTPPort on boundary-denied port raised %d cards, want 0", s.checkpoints.asks)
		}

		// Combined listen + connect via real Execute -> preflightLocalNetworkCapability -> real broker.
		args := map[string]any{
			"command": "echo hi",
			"capability_request": map[string]any{
				"local_listen":     map[string]any{"ports": []any{8080}},
				"loopback_connect": map[string]any{"ports": []any{2049}},
			},
		}
		if _, err := exec.Execute(s.ctx, "command", args, tc); err == nil {
			t.Fatal("Execute allowed a combined request containing a boundary-denied loopback port")
		}
		if s.checkpoints.asks != 0 {
			t.Fatalf("combined local_network on boundary-denied port raised %d cards, want 0", s.checkpoints.asks)
		}
	})

	t.Run("post-refusal review asks no card for one-use temp refusal", func(t *testing.T) {
		t.Parallel()
		s := newDenialInvariantStores(t)
		b := &WriteRootCheckpointBroker{
			Authority: settings.BypassApprovalGate{}, Checkpoints: s.checkpoints, Store: s.store.Sessions,
			Runtime: s.write, ReadRuntime: s.read, Posture: strict,
		}
		reviews := b.ReviewPathRefusals(s.ctx, command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID: s.invokingSession, ToolCallID: "call-post-1", ProjectDir: projectDir,
			},
			Observation: confinetest.Judged(confine.Observation{
				Applied: true, TerminationReason: "exited", FailedStages: []string{"go"},
				Refusals: confine.SandboxRefusals{
					Witness: confine.WitnessKernel,
					Refusals: []confine.SandboxRefusal{{
						Operation: "file-write-create",
						Target:    "/private/var/folders/0k/x/T/TemporaryItems/NSIRD_go_123456",
						Process:   "go",
						Count:     1,
						Recovery:  confine.RecoverWriteRoot,
						Grant:     "/private/var/folders/0k/x/T/TemporaryItems/NSIRD_go_123456",
						Layer:     confine.FloorOutsideWriteRoots,
					}},
				},
			}),
			Await: true,
		})
		if len(reviews) != 0 || s.checkpoints.asks != 0 {
			t.Fatalf("post-refusal review = %+v (asks=%d), want empty with 0 cards", reviews, s.checkpoints.asks)
		}
	})
}
