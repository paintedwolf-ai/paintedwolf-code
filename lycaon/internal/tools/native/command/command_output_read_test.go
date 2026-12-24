package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func loadCommandOutputSchemas(t *testing.T) (rawSchema, projectedSchema map[string]any) {
	t.Helper()
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "load catalog", err)
	cfg, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	testutil.FailErr(t, "load effective tool schemas", err)
	meta, ok := cfg.ToolMeta("command_output")
	if !ok {
		t.Fatal("command_output schema missing")
	}
	return meta.ArgsSchema, toolschema.ProjectArgsSchema(meta.ArgsSchema)
}

func newScreenedBackgroundRegistry(t *testing.T) *bgprocess.Registry {
	t.Helper()
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() {
		_ = reg.Lifecycle.Close(context.Background())
	})
	return reg
}

func joinedDecodedChunks(t *testing.T, decoded map[string]any) string {
	t.Helper()
	rawChunks, ok := decoded["chunks"].([]any)
	if !ok {
		t.Fatalf("chunks = %T (%v), want []any", decoded["chunks"], decoded["chunks"])
	}
	var b strings.Builder
	for _, item := range rawChunks {
		chunk, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("chunk = %T, want object", item)
		}
		text, _ := chunk["text"].(string)
		b.WriteString(text)
	}
	return b.String()
}

func TestCommandOutputCursorRoundTripThroughProductionValidation(t *testing.T) {
	rawSchema, projectedSchema := loadCommandOutputSchemas(t)
	reg := newScreenedBackgroundRegistry(t)
	sessionID := "cursor-roundtrip-session"
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sessionID}}

	phase1Ready := make(chan struct{})
	releasePhase2 := make(chan struct{})
	handle, err := reg.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID:   sessionID,
		CommandLine: "streamed-phases",
		OriginTool:  "command",
		ToolCallID:  "call-1",
		Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			if _, wErr := io.WriteString(stdout, "alpha\n"); wErr != nil {
				return bgprocess.ProgramJobResult{ExitCode: 1}, wErr
			}
			close(phase1Ready)
			<-releasePhase2
			if _, wErr := io.WriteString(stdout, "beta\n"); wErr != nil {
				return bgprocess.ProgramJobResult{ExitCode: 1}, wErr
			}
			return bgprocess.ProgramJobResult{ExitCode: 0}, nil
		},
	})
	testutil.FailErr(t, "start background program", err)
	<-phase1Ready

	outputTool := &CommandOutputTool{Registry: reg}

	// First read starts at integer cursor 0.
	firstArgs := map[string]any{"handle": handle, "cursor": 0}
	for label, schema := range map[string]map[string]any{"raw": rawSchema, "projected": projectedSchema} {
		if reject := tools.ValidateCallArguments("command_output", firstArgs, schema, tctx); reject != nil {
			t.Fatalf("first read rejected by %s schema: %#v", label, reject)
		}
	}
	firstJSON, err := outputTool.Run(t.Context(), firstArgs, tctx)
	testutil.FailErr(t, "first command_output read", err)

	var firstResult map[string]any
	testutil.FailErr(t, "decode first result", json.Unmarshal([]byte(firstJSON), &firstResult))
	if firstResult["cursor"] != "0" || firstResult["next_cursor"] != "6" || firstResult["running"] != true {
		t.Fatalf("unexpected first result cursor state: %#v", firstResult)
	}
	if got := joinedDecodedChunks(t, firstResult); got != "alpha\n" {
		t.Fatalf("first read chunks = %q, want %q", got, "alpha\n")
	}

	close(releasePhase2)
	_, _, err = reg.Lifecycle.Wait(t.Context(), sessionID, handle)
	testutil.FailErr(t, "wait for background program", err)

	// Feed the unchanged returned next_cursor JSON value into the subsequent request.
	secondArgs := map[string]any{"handle": handle, "cursor": firstResult["next_cursor"]}
	for label, schema := range map[string]map[string]any{"raw": rawSchema, "projected": projectedSchema} {
		if reject := tools.ValidateCallArguments("command_output", secondArgs, schema, tctx); reject != nil {
			t.Fatalf("subsequent read with unchanged next_cursor (%T %v) rejected by %s schema: %#v", firstResult["next_cursor"], firstResult["next_cursor"], label, reject)
		}
	}
	secondJSON, err := outputTool.Run(t.Context(), secondArgs, tctx)
	testutil.FailErr(t, "subsequent command_output read", err)

	var secondResult map[string]any
	testutil.FailErr(t, "decode second result", json.Unmarshal([]byte(secondJSON), &secondResult))
	if secondResult["cursor"] != "6" || secondResult["next_cursor"] != "11" || secondResult["running"] != false {
		t.Fatalf("unexpected second result cursor state: %#v", secondResult)
	}
	if got := joinedDecodedChunks(t, secondResult); got != "beta\n" {
		t.Fatalf("subsequent read chunks = %q, want only %q", got, "beta\n")
	}
}

func TestCommandOutputLargeOffsetRetainsExactPrecision(t *testing.T) {
	const largeOffset int64 = (1 << 53) + 37
	if int64(float64(largeOffset)) == largeOffset {
		t.Fatalf("largeOffset %d must exceed IEEE-754 float64 exact integer precision", largeOffset)
	}
	wantDecimal := strconv.FormatInt(largeOffset, 10)

	rawSchema, projectedSchema := loadCommandOutputSchemas(t)
	reg := newScreenedBackgroundRegistry(t)
	sessionID := "large-offset-session"
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sessionID}}

	gate := make(chan struct{})
	defer close(gate)
	handle, err := reg.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID:   sessionID,
		CommandLine: "long-stream",
		OriginTool:  "command",
		ToolCallID:  "call-large",
		Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, _ = io.WriteString(stdout, "hi\n")
			<-gate
			return bgprocess.ProgramJobResult{ExitCode: 0}, nil
		},
	})
	testutil.FailErr(t, "start background program", err)

	// Encode a real commandOutputResult at a >2^53 offset and unmarshal with standard encoding/json.
	priorPayload := commandOutputResult{
		commandOutput: commandOutputOf(bgprocess.RawOutput{
			Handle:  handle,
			From:    largeOffset - 5,
			Next:    largeOffset,
			Chunks:  []bgprocess.OutputChunk{},
			Running: true,
		}, ""),
	}
	priorBytes, err := literaljson.Marshal(priorPayload)
	testutil.FailErr(t, "encode large-offset command_output payload", err)

	var priorDecoded map[string]any
	testutil.FailErr(t, "decode large-offset command_output payload", json.Unmarshal(priorBytes, &priorDecoded))

	nextArgs := map[string]any{"handle": handle, "cursor": priorDecoded["next_cursor"]}
	for label, schema := range map[string]map[string]any{"raw": rawSchema, "projected": projectedSchema} {
		if reject := tools.ValidateCallArguments("command_output", nextArgs, schema, tctx); reject != nil {
			t.Fatalf("large-offset continuation rejected by %s schema: %#v", label, reject)
		}
	}

	outputTool := &CommandOutputTool{Registry: reg}
	outJSON, err := outputTool.Run(t.Context(), nextArgs, tctx)
	testutil.FailErr(t, "run command_output at large offset", err)

	var outDecoded map[string]any
	testutil.FailErr(t, "decode large-offset read result", json.Unmarshal([]byte(outJSON), &outDecoded))
	if outDecoded["cursor"] != wantDecimal {
		t.Fatalf("cursor = %v, want exact %q", outDecoded["cursor"], wantDecimal)
	}

	// Also verify json.Number (UseNumber decoding) preserves exact 64-bit integer offsets.
	dec := json.NewDecoder(bytes.NewBufferString(`{"handle":"` + handle + `","cursor":` + wantDecimal + `}`))
	dec.UseNumber()
	var numArgs map[string]any
	testutil.FailErr(t, "decode json.Number args", dec.Decode(&numArgs))
	if reject := tools.ValidateCallArguments("command_output", numArgs, projectedSchema, tctx); reject != nil {
		t.Fatalf("json.Number cursor rejected by projected schema: %#v", reject)
	}
	numOutJSON, err := outputTool.Run(t.Context(), numArgs, tctx)
	testutil.FailErr(t, "run command_output with json.Number cursor", err)
	var numOutDecoded map[string]any
	testutil.FailErr(t, "decode json.Number read result", json.Unmarshal([]byte(numOutJSON), &numOutDecoded))
	if numOutDecoded["cursor"] != wantDecimal {
		t.Fatalf("json.Number cursor = %v, want exact %q", numOutDecoded["cursor"], wantDecimal)
	}
}

func TestCommandOutputRejectsInvalidCursorsLocally(t *testing.T) {
	_, projectedSchema := loadCommandOutputSchemas(t)
	reg := newScreenedBackgroundRegistry(t)
	sessionID := "invalid-cursor-session"
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sessionID}}

	gate := make(chan struct{})
	defer close(gate)
	handle, err := reg.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID:   sessionID,
		CommandLine: "idle",
		OriginTool:  "command",
		ToolCallID:  "call-invalid",
		Run: func(_ context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			<-gate
			return bgprocess.ProgramJobResult{ExitCode: 0}, nil
		},
	})
	testutil.FailErr(t, "start background program", err)

	for _, bad := range []any{-1, 1.5, "", "abc", "-5", "01", " 5"} {
		args := map[string]any{"handle": handle, "cursor": bad}
		reject := tools.ValidateCallArguments("command_output", args, projectedSchema, tctx)
		if reject == nil || reject.Code != policycode.ToolArgsInvalid {
			t.Fatalf("ValidateCallArguments(%#v) = %#v, want TOOL_ARGS_INVALID", bad, reject)
		}
	}

	outputTool := &CommandOutputTool{Registry: reg}
	for _, bad := range []any{-1, 1.5, "", "abc", "-5", "01", "9999999999999999999", true} {
		_, runErr := outputTool.Run(t.Context(), map[string]any{"handle": handle, "cursor": bad}, tctx)
		var reject *toolrejection.ToolReject
		if !errors.As(runErr, &reject) || reject.Code != policycode.ToolArgsInvalid {
			t.Fatalf("Run(%#v) err = %v, want TOOL_ARGS_INVALID ToolReject", bad, runErr)
		}
	}
}

// One command_output occurrence reads the job once: a refused destination
// leaves the job unread, a saved read files the exact response, and a replay
// of the occurrence returns the recorded response without reading again.
func TestCommandOutputSaveAsReadsTheJobOnce(t *testing.T) {
	registry := newScreenedBackgroundRegistry(t)
	handle, err := registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: "sess",
		Run: func(_ context.Context, out, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, _ = io.WriteString(out, "amber\n")
			return bgprocess.ProgramJobResult{}, nil
		},
	})
	testutil.FailErr(t, "start job", err)
	_, _, err = registry.Lifecycle.Wait(t.Context(), "sess", handle)
	testutil.FailErr(t, "wait job", err)

	scratchDir, metaDir := t.TempDir(), t.TempDir()
	toolCtx := func(invocation string) tools.ToolContext {
		return tools.ToolContext{
			Invocation: tools.Invocation{ID: invocation},
			Identity:   tools.InvocationIdentity{SessionID: "sess", MessageID: "m1", ToolCallID: invocation},
			Host: tools.InvocationHost{
				SessionScratchDir:           scratchDir,
				SessionScratchExportMetaDir: metaDir,
				ScratchExport: scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), scratchexport.FileOutcomes{
					MetaRoot: func(context.Context, string) (string, error) { return metaDir, nil },
				}),
				MaxToolSpillBytes:     64 << 20,
				AuthorizeScratchWrite: func(context.Context, scratch.Destination) error { return nil },
			},
			Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		}
	}
	run := tools.WithSaveAs(commandOutputToolName, (&CommandOutputTool{Registry: registry}).Run)
	args := func(dest string) map[string]any {
		return map[string]any{"handle": handle, "cursor": 0.0, "save_as": dest}
	}

	_, err = run(t.Context(), args("../escape.json"), toolCtx("refused"))
	if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code.String() != "SCRATCH_EXPORT_INVALID_DESTINATION" {
		t.Fatalf("invalid destination err = %v", err)
	}
	if known, running := registry.State("sess", handle); !known || running {
		t.Fatalf("job state changed: known=%v running=%v", known, running)
	}

	saved, err := run(t.Context(), args("out.json"), toolCtx("saved"))
	testutil.FailErr(t, "save command output", err)
	var summary struct {
		Saved struct {
			Path     string `json:"path"`
			Complete bool   `json:"complete"`
		} `json:"saved"`
	}
	testutil.FailErr(t, "decode saved summary", json.Unmarshal([]byte(saved), &summary))
	if summary.Saved.Path != "$scratch/out.json" || !summary.Saved.Complete {
		t.Fatalf("saved summary = %s", saved)
	}
	body, err := os.ReadFile(filepath.Join(scratchDir, "out.json"))
	testutil.FailErr(t, "read saved file", err)
	if !json.Valid(body) || !strings.Contains(string(body), `"text":"amber\n"`) || !strings.Contains(string(body), `"handle":"`+handle+`"`) {
		t.Fatalf("saved response = %s", body)
	}

	replayed, err := run(t.Context(), args("out.json"), toolCtx("saved"))
	testutil.FailErr(t, "replay occurrence", err)
	if replayed != saved {
		t.Fatalf("replay = %s, want %s", replayed, saved)
	}
	_, err = run(t.Context(), args("out.json"), toolCtx("collides"))
	if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code.String() != "SCRATCH_EXPORT_DESTINATION_EXISTS" {
		t.Fatalf("colliding destination err = %v", err)
	}
}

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

	run := tools.WithSaveAs(commandOutputToolName, (&CommandOutputTool{Registry: reg}).Run)
	tc := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-cmd-1"},
		Identity:   tools.InvocationIdentity{SessionID: "sess-cmd", ToolCallID: "call-cmd-1"},
		Effects:    tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: metaRoot,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratch.Destination) error { return nil },
			MaxToolSpillBytes:           64 << 20,
		},
	}

	raw, err := run(ctx, map[string]any{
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
	if env.Saved.Path != "$scratch/cmd-out.json" {
		t.Fatalf("saved.path = %q, want $scratch/cmd-out.json", env.Saved.Path)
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
	replay, err := run(ctx, map[string]any{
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
	fallback, err := run(ctx, map[string]any{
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
