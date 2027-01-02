package session

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestBrokersAskNoQuestionWhoseYesCannotHelp(t *testing.T) {
	t.Parallel()
	strict := func(string) gate.Posture { return gate.PostureStrict }
	projectDir := t.TempDir()

	t.Run("one-use temp write asks no card", func(t *testing.T) {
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
		if res.Authorized || !res.Denied || res.Raised || s.checkpoints.asks != 0 {
			t.Fatalf("one-use temp write outcome = %+v (asks=%d), want denied with 0 cards", res, s.checkpoints.asks)
		}
	})

	t.Run("one-use temp read asks no card", func(t *testing.T) {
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
		if res.Authorized || !res.Denied || res.Raised || s.checkpoints.asks != 0 {
			t.Fatalf("one-use temp read outcome = %+v (asks=%d), want denied with 0 cards", res, s.checkpoints.asks)
		}
	})

	t.Run("boundary-denied loopback port asks no card", func(t *testing.T) {
		t.Parallel()
		s := newDenialInvariantStores(t)
		b := &LocalNetworkCheckpointBroker{
			Checkpoints: s.checkpoints, Store: s.store.Sessions, Listen: s.listen, Loopback: s.loopback,
			Provenance: denialInvariantProvenance{}, Posture: strict,
			DeniedLoopbackPorts: func(context.Context, string) []uint16 { return []uint16{2049} },
		}
		res, err := b.AwaitLoopback(s.ctx, tools.LoopbackConnectAsk{
			SessionID: s.invokingSession, ToolCallID: "call-net-1", ProjectDir: projectDir, Ports: []uint16{2049},
		})
		testutil.FailErr(t, "AwaitLoopback denied port", err)
		if res.Authorized || !res.Denied || res.Raised || s.checkpoints.asks != 0 {
			t.Fatalf("denied loopback port outcome = %+v (asks=%d), want denied with 0 cards", res, s.checkpoints.asks)
		}
		combined, err := b.AwaitCombined(s.ctx, tools.LocalNetworkAsk{
			SessionID: s.invokingSession, ToolCallID: "call-net-2", ProjectDir: projectDir,
			ListenPorts: []uint16{8080}, ConnectPorts: []uint16{2049},
		})
		testutil.FailErr(t, "AwaitCombined denied port", err)
		if combined.Authorized || !combined.Denied || combined.Raised || s.checkpoints.asks != 0 {
			t.Fatalf("combined denied loopback port outcome = %+v (asks=%d), want denied with 0 cards", combined, s.checkpoints.asks)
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
