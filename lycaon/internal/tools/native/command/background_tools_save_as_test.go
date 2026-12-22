package command

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestCommandOutputSaveAsPreservesTruncationRefusalsExitAndReplays(t *testing.T) {
	ctx := t.Context()
	scratchRoot := t.TempDir()
	metaRoot := t.TempDir()
	outcomes := scratchexport.FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return metaRoot, nil }}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	cfg := bgprocess.DefaultConfig()
	cfg.RingBufferBytes = 64
	reg := bgprocess.NewRegistry(cfg, bgprocess.Hooks{})
	reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() {
		_ = reg.Lifecycle.Close(context.Background())
	})

	refusals := confine.SandboxRefusals{
		Witness: confine.WitnessKernel,
		Refusals: []confine.SandboxRefusal{{
			Operation: "file-read-data",
			Target:    "/etc/secret",
			Process:   "cat",
			Count:     1,
			Recovery:  confine.RecoverReadPath,
		}},
	}
	handle, err := reg.StartProgram(ctx, bgprocess.ProgramJobSpec{
		SessionID:   "sess-cmd",
		ProjectID:   "proj-1",
		CommandLine: "echo big",
		OriginTool:  "command",
		ToolCallID:  "call-cmd-1",
		History: bgprocess.ProgramHistory{
			Boundary: confine.Boundary{Applied: true},
			Report:   confine.Report{Confined: true},
			Settled:  refusals,
		},
		Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			// RingBuffer evicts on the write AFTER totalBytes exceeds maxBytes,
			// so write multiple chunks past the 64-byte cap to trigger producer truncation.
			for range 4 {
				_, _ = io.WriteString(stdout, "line-of-output-exceeding-buffer-cap\n")
			}
			return bgprocess.ProgramJobResult{
				ExitCode: 7,
				Observation: &confine.Observation{
					Applied:  true,
					Refusals: refusals,
				},
			}, nil
		},
	})
	testutil.FailErr(t, "start bg program", err)
	testutil.WaitFor(t, "bg program completed", func() bool {
		return !reg.HasRunning("sess-cmd")
	})

	tool := &CommandOutputTool{Registry: reg}
	tc := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-cmd-1"},
		Identity:   tools.InvocationIdentity{SessionID: "sess-cmd", ToolCallID: "call-cmd-1"},
		Effects:    tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: metaRoot,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
			MaxToolSpillBytes:           64 << 20,
		},
	}

	raw, err := tool.Run(ctx, map[string]any{
		"handle":  handle,
		"cursor":  0,
		"save_as": "cmd-out.json",
	}, tc)
	testutil.FailErr(t, "command_output save_as", err)

	var env struct {
		Saved             scratchexport.SavedSummary `json:"saved"`
		Handle            string                     `json:"handle"`
		Running           bool                       `json:"running"`
		Truncated         bool                       `json:"truncated"`
		ExitCode          *int                       `json:"exit_code"`
		TerminationReason string                     `json:"termination_reason"`
		SandboxRefusals   []confine.SandboxRefusal   `json:"sandbox_refusals"`
	}
	testutil.FailErr(t, "decode command_output saved envelope", json.Unmarshal([]byte(raw), &env))
	if env.Saved.Path != "@scratch/cmd-out.json" {
		t.Fatalf("saved.path = %q, want @scratch/cmd-out.json", env.Saved.Path)
	}
	if !env.Saved.ProducerTruncated || env.Saved.Complete || !env.Truncated {
		t.Fatalf("producer truncation lost in saved envelope: saved=%+v truncated=%v", env.Saved, env.Truncated)
	}
	if env.ExitCode == nil || *env.ExitCode != 7 || env.TerminationReason != string(bgprocess.TerminationExited) {
		t.Fatalf("exit/termination lost: exit=%v reason=%q", env.ExitCode, env.TerminationReason)
	}
	if len(env.SandboxRefusals) != 1 || env.SandboxRefusals[0].Operation != "file-read-data" {
		t.Fatalf("refusals lost inline: refusals=%+v", env.SandboxRefusals)
	}

	// Saved file contains the full authoritative JSON payload.
	savedBytes, err := os.ReadFile(filepath.Join(scratchRoot, "cmd-out.json"))
	testutil.FailErr(t, "read saved cmd-out.json", err)
	if !json.Valid(savedBytes) {
		t.Fatalf("saved file is not valid JSON: %s", string(savedBytes))
	}

	// Same-occurrence replay returns identical response without re-consuming.
	replay, err := tool.Run(ctx, map[string]any{
		"handle":  handle,
		"cursor":  0,
		"save_as": "cmd-out.json",
	}, tc)
	testutil.FailErr(t, "command_output save_as replay", err)
	if replay != raw {
		t.Fatalf("replay differed:\ngot:  %s\nwant: %s", replay, raw)
	}

	// Post-consumption export failure (tight ceiling) falls back inline with export_error.
	tightTC := tc
	tightTC.Invocation.ID = "inv-cmd-tight"
	tightTC.Host.MaxToolSpillBytes = 16
	fallback, err := tool.Run(ctx, map[string]any{
		"handle":  handle,
		"cursor":  0,
		"save_as": "cmd-tight.json",
	}, tightTC)
	testutil.FailErr(t, "command_output tight fallback", err)
	var fb map[string]any
	testutil.FailErr(t, "decode fallback", json.Unmarshal([]byte(fallback), &fb))
	if _, ok := fb["export_error"]; !ok {
		t.Fatalf("expected export_error in tight fallback, got %+v", fb)
	}
}
