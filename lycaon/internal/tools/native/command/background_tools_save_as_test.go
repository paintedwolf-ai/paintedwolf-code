package command

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestCommandOutputSaveAsPreservesTruncationRefusalsExitAndReplays(t *testing.T) {
	ctx := t.Context()
	scratchRoot := t.TempDir()
	metaRoot := t.TempDir()
	outcomes := scratchexport.FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return metaRoot, nil }}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	reg := bgprocess.NewRegistry(64)
	handle, err := reg.Register("sess-cmd", "proj-1", "echo big", false)
	testutil.FailErr(t, "register bg job", err)
	// Overflow the 64-byte ring buffer so producer truncation is true.
	reg.Output.Append(ctx, "sess-cmd", handle, "stdout", []byte(strings.Repeat("line-of-output\n", 10)))
	reg.SetConfinement("sess-cmd", handle, bgprocess.JobConfinement{
		Report: confine.Report{
			BoundaryRefusal: "sandbox_refused",
			SandboxRefusals: []confine.SandboxRefusal{{Operation: "file-read-data", Target: "/etc/secret"}},
		},
	})
	reg.Finish("sess-cmd", handle, 7, bgprocess.TerminationExited)

	tool := &CommandOutputTool{Registry: reg}
	tc := tools.ToolContext{
		Identity:   tools.ToolIdentity{SessionID: "sess-cmd", ToolCallID: "call-cmd-1"},
		Invocation: tools.InvocationContext{ID: "inv-cmd-1"},
		Effects:    tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Host: tools.HostRuntime{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: metaRoot,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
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
		BoundaryRefusal   string                     `json:"boundary_refusal"`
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
	if env.BoundaryRefusal != "sandbox_refused" || len(env.SandboxRefusals) != 1 {
		t.Fatalf("refusals lost inline: boundary=%q refusals=%+v", env.BoundaryRefusal, env.SandboxRefusals)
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
