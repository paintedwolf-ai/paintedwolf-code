package native_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestTerminalOpenNativeFzfWithoutUpstreamBinary(t *testing.T) {
	// Gate A13: upstream fzf binary completely absent from PATH.
	t.Setenv("PATH", "")

	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register terminal tools", native.RegisterTerminalSessionTools(reg, bg))

	dir := t.TempDir()
	for _, name := range []string{"alpha.go", "beta.go", "crossbar.go"} {
		testutil.FailErr(t, "write fixture "+name, os.WriteFile(filepath.Join(dir, name), []byte("package main\n"), 0o600))
	}

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-a13", ProjectID: "proj-a13"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
	}

	// 1. Open native fzf via terminal_open (argv path, zero external fzf binary).
	openRaw, err := reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf",
	}, tctx)
	testutil.FailErr(t, "terminal_open fzf", err)
	var opened terminal.OpenResult
	testutil.FailErr(t, "unmarshal open", json.Unmarshal([]byte(openRaw), &opened))
	if !opened.Running || opened.Snapshot == nil {
		t.Fatalf("expected running fzf terminal with screen snapshot, got %s", openRaw)
	}
	screenText := strings.Join(opened.Snapshot.Lines, "\n")
	if !strings.Contains(screenText, "crossbar.go") {
		t.Fatalf("expected initial fzf screen to list crossbar.go, got:\n%s", screenText)
	}

	// 2. While interactive fzf is held open, run an independent pure fzf -f filter concurrently.
	searchOwners, err := search.NewOwners(native.ExecutionRevisions{}, nil, nil)
	testutil.FailErr(t, "new search owners", err)
	paths, err := projectpaths.NewProgramPaths(context.Background(), nil, tctx, dir)
	testutil.FailErr(t, "program paths", err)
	prep, err := searchOwners.Prepare(paths, nil, commandprogram.OperationRequest{
		OperationID: "fzf",
		Argv:        commandprogram.Fields{{Value: "fzf"}, {Value: "-f"}, {Value: "crsbr"}},
	})
	testutil.FailErr(t, "prepare fzf filter", err)
	var filterOut strings.Builder
	filterRes, err := prep.InvokeOwner(context.Background(), tctx, commandprogram.Streams{
		Input:  ioNopCloser("alpha.go\ncrossbar.go\n"),
		Output: &filterOut,
		Error:  &strings.Builder{},
	})
	testutil.FailErr(t, "run concurrent fzf filter", err)
	if filterRes.Status != 0 || filterOut.String() != "crossbar.go\n" {
		t.Fatalf("concurrent filter result = status %d out %q, want 0 and crossbar.go", filterRes.Status, filterOut.String())
	}

	// 3. Resize live terminal and type query via terminal_send.
	testutil.FailErr(t, "resize fzf terminal", bg.Terminal.ResizePTY(tctx.Identity.SessionID, opened.ID, lycexec.WinSize{Cols: 100, Rows: 30}))
	sendRaw, err := reg.Run(context.Background(), terminal.SendToolName, map[string]any{
		"id":      opened.ID,
		"input":   "crsbr",
		"observe": "screen",
	}, tctx)
	testutil.FailErr(t, "terminal_send query", err)
	var sent terminal.SendResult
	testutil.FailErr(t, "unmarshal send", json.Unmarshal([]byte(sendRaw), &sent))
	if sent.Snapshot == nil || !strings.Contains(strings.Join(sent.Snapshot.Lines, "\n"), "crsbr") {
		t.Fatalf("expected query crsbr on screen, got %s", sendRaw)
	}

	// 4. Accept selection with {Enter} and observe output + exit status 0.
	_, err = reg.Run(context.Background(), terminal.SendToolName, map[string]any{
		"id":      opened.ID,
		"input":   "{Enter}",
		"observe": "ack",
	}, tctx)
	testutil.FailErr(t, "terminal_send Enter", err)

	readRaw, err := reg.Run(context.Background(), terminal.ReadToolName, map[string]any{
		"id":         opened.ID,
		"idle_ms":    100.0,
		"timeout_ms": 2000.0,
	}, tctx)
	testutil.FailErr(t, "terminal_read accepted selection", err)
	var readRes terminal.TerminalReadResult
	testutil.FailErr(t, "unmarshal read", json.Unmarshal([]byte(readRaw), &readRes))
	if !strings.Contains(readRes.Text, "crossbar.go") {
		t.Fatalf("expected accepted selection crossbar.go in terminal_read, got %q", readRes.Text)
	}
	if readRes.ExitCode == nil || *readRes.ExitCode != 0 {
		t.Fatalf("expected exit code 0 on accept, got %v", readRes.ExitCode)
	}

	// 5. Open a second session and cancel via {Esc}, verifying exit code 130.
	open2Raw, err := reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf",
	}, tctx)
	testutil.FailErr(t, "terminal_open second fzf", err)
	var opened2 terminal.OpenResult
	testutil.FailErr(t, "unmarshal open2", json.Unmarshal([]byte(open2Raw), &opened2))
	_, err = reg.Run(context.Background(), terminal.SendToolName, map[string]any{
		"id":      opened2.ID,
		"input":   "{Esc}",
		"observe": "ack",
	}, tctx)
	testutil.FailErr(t, "terminal_send Esc", err)
	read2Raw, err := reg.Run(context.Background(), terminal.ReadToolName, map[string]any{
		"id":         opened2.ID,
		"idle_ms":    100.0,
		"timeout_ms": 2000.0,
	}, tctx)
	testutil.FailErr(t, "terminal_read abort", err)
	var read2 terminal.TerminalReadResult
	testutil.FailErr(t, "unmarshal read2", json.Unmarshal([]byte(read2Raw), &read2))
	if read2.ExitCode == nil || *read2.ExitCode != 130 {
		t.Fatalf("expected exit code 130 on Esc abort, got %v", read2.ExitCode)
	}

	// 6. Open a third session and close via terminal_close (Stop), verifying exit code 130.
	open3Raw, err := reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf",
	}, tctx)
	testutil.FailErr(t, "terminal_open third fzf", err)
	var opened3 terminal.OpenResult
	testutil.FailErr(t, "unmarshal open3", json.Unmarshal([]byte(open3Raw), &opened3))
	closeRaw, err := reg.Run(context.Background(), terminal.CloseToolName, map[string]any{
		"id": opened3.ID,
	}, tctx)
	testutil.FailErr(t, "terminal_close fzf", err)
	if !strings.Contains(closeRaw, `"exit_code":130`) {
		t.Fatalf("expected exit_code 130 on terminal_close, got %s", closeRaw)
	}

	// 7. Denied effects through terminal_open return structured ToolReject with zero fallback.
	_, err = reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf --listen localhost:0",
	}, tctx)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != "FZF_LISTEN_REFUSED" {
		t.Fatalf("denied --listen through terminal_open = %v, want ToolReject FZF_LISTEN_REFUSED", err)
	}

	_, err = reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf --history /etc/passwd",
	}, tctx)
	reject = toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != "FZF_HISTORY_REFUSED" {
		t.Fatalf("denied --history through terminal_open = %v, want ToolReject FZF_HISTORY_REFUSED", err)
	}
}

func ioNopCloser(s string) *nopStringCloser { return &nopStringCloser{Reader: strings.NewReader(s)} }

type nopStringCloser struct{ *strings.Reader }

func (*nopStringCloser) Close() error { return nil }
