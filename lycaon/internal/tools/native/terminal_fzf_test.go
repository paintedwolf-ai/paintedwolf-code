package native_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/fzfhost"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watchers"
	"github.com/lycaon/lycaon/pkg/api"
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
	prep, err := searchOwners.Prepare(context.Background(), paths, nil, commandprogram.OperationRequest{
		OperationID: "fzf",
		Argv:        commandprogram.Fields{{Value: "fzf"}, {Value: "-f"}, {Value: "crsbr"}},
		Environment: []string{},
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

	// 7. Denied effects through terminal_open return structured ToolReject with
	// zero fallback, and each emitted code resolves to registered stock guidance
	// whose selector covers terminal_open.
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock hint registry", err)
	assertTerminalOpenGuidance := func(code string) {
		entry, ok := hints.HintCodes[code]
		if !ok {
			t.Fatalf("missing stock guidance entry for %s", code)
		}
		if !slices.Contains(entry.Tools, terminal.OpenToolName) {
			t.Fatalf("stock guidance entry %s selector.tools=%v missing %s", code, entry.Tools, terminal.OpenToolName)
		}
	}

	_, err = reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf --listen localhost:0",
	}, tctx)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.FzfListenRefused {
		t.Fatalf("denied --listen through terminal_open = %v, want ToolReject FZF_LISTEN_REFUSED", err)
	}
	assertTerminalOpenGuidance(reject.Code.String())

	_, err = reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf --history /etc/passwd",
	}, tctx)
	reject = toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.FzfHistoryRefused {
		t.Fatalf("denied --history through terminal_open = %v, want ToolReject FZF_HISTORY_REFUSED", err)
	}
	assertTerminalOpenGuidance(reject.Code.String())
}

func ioNopCloser(s string) *nopStringCloser { return &nopStringCloser{Reader: strings.NewReader(s)} }

type nopStringCloser struct{ *strings.Reader }

func (*nopStringCloser) Close() error { return nil }

func TestTerminalAndCommandFzfPairedAllowedDeniedAuthority(t *testing.T) {
	t.Setenv("PATH", "")

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "coordinator", Tools: map[string]bool{"read": true, "write": true, "command": true, "terminal_open": true}},
	})
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register terminal tools", native.RegisterTerminalSessionTools(reg, bg, terminal.WithBoundary(boundary)))

	dir := t.TempDir()
	testutil.FailErr(t, "write crossbar.go", os.WriteFile(filepath.Join(dir, "crossbar.go"), []byte("package main\n"), 0o600))
	testutil.FailErr(t, "write .env", os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=1\n"), 0o600))
	testutil.FailErr(t, "write opts.txt", os.WriteFile(filepath.Join(dir, "opts.txt"), []byte("--no-sort\n"), 0o600))

	// 1. Walker hides credential files (.env) while showing ordinary project files.
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-pair", ProjectID: "proj-pair", Agent: "coordinator"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}, SourceWorkspaceKind: api.SourceWorkspaceKindProject},
	}
	openRaw, err := reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf",
		"env":     map[string]any{"FZF_DEFAULT_OPTS_FILE": "opts.txt"},
	}, tctx)
	testutil.FailErr(t, "terminal_open with admitted opts.txt", err)
	var opened terminal.OpenResult
	testutil.FailErr(t, "unmarshal open", json.Unmarshal([]byte(openRaw), &opened))
	screen := strings.Join(opened.Snapshot.Lines, "\n")
	if !strings.Contains(screen, "crossbar.go") || strings.Contains(screen, ".env") {
		t.Fatalf("walker visibility mismatch (must show crossbar.go, hide .env):\n%s", screen)
	}
	_, err = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": opened.ID}, tctx)
	testutil.FailErr(t, "close walker session", err)

	// 2. Option file outside root is refused at terminal_open.
	_, err = reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf",
		"env":     map[string]any{"FZF_DEFAULT_OPTS_FILE": "/etc/passwd"},
	}, tctx)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.FzfOptsFileRefused {
		t.Fatalf("outside-root FZF_DEFAULT_OPTS_FILE = %v, want FZF_OPTS_FILE_REFUSED", err)
	}

	// 3. Listen paired allowed vs denied through production terminal_open.
	_, err = reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf --listen localhost:0",
	}, tctx)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.FzfListenRefused {
		t.Fatalf("ungranted --listen = %v, want FZF_LISTEN_REFUSED", err)
	}
	tctxListen := tctx
	tctxListen.Local.LocalListenGranted = true
	listenOpenRaw, err := reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf --listen localhost:0",
	}, tctxListen)
	testutil.FailErr(t, "granted --listen", err)
	var listenOpened terminal.OpenResult
	testutil.FailErr(t, "unmarshal listen open", json.Unmarshal([]byte(listenOpenRaw), &listenOpened))
	_, err = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": listenOpened.ID}, tctxListen)
	testutil.FailErr(t, "close granted --listen", err)

	// Even with LocalListenGranted, --listen-unsafe remains refused.
	_, err = reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf --listen-unsafe localhost:0",
	}, tctxListen)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.FzfListenRefused {
		t.Fatalf("ungranted --listen-unsafe = %v, want FZF_LISTEN_REFUSED", err)
	}

	// 4. Portable command fzf --history read/write separation (no default booleans)
	// and parity with pinned fzf v0.73.1 filter-mode semantics:
	// --history <path> -f <query> creates an empty file if missing, leaves an existing
	// file unchanged, and executes full ranked filter behavior through runFzfFilter.
	searchOwners, err := search.NewOwners(native.ExecutionRevisions{Boundary: boundary}, nil, nil)
	testutil.FailErr(t, "new search owners", err)
	searchOwners.FzfEffect = &search.HostFzfEffectPort{}

	// 4a. Read-only session refuses --history write and leaves disk untouched.
	roCtx := tctx
	roCtx.Identity.Agent = "coordinator"
	roCtx.Source.ReadOnly = true
	roPaths, err := projectpaths.NewProgramPaths(context.Background(), boundary, roCtx, dir)
	testutil.FailErr(t, "ro program paths", err)
	roPrep, err := searchOwners.Prepare(context.Background(), roPaths, nil, commandprogram.OperationRequest{
		OperationID: "fzf",
		Argv:        commandprogram.Fields{{Value: "fzf"}, {Value: "--history"}, {Value: "hist.txt"}, {Value: "-f"}, {Value: "src"}},
		Environment: []string{},
	})
	testutil.FailErr(t, "prepare ro history", err)
	_, err = roPrep.InvokeOwner(context.Background(), roCtx, commandprogram.Streams{
		Input:  ioNopCloser("other/src.go\nsrc/a.go\n"),
		Output: &strings.Builder{},
		Error:  &strings.Builder{},
	})
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.FzfHistoryRefused {
		t.Fatalf("read-only --history write = %v, want FZF_HISTORY_REFUSED", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "hist.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("read-only refused --history must not create hist.txt: %v", statErr)
	}

	// 4b. Writable session admits --history inside root, creates empty file when missing,
	// and runs full ranked filter parity (src/a.go ranks above other/src.go for query "src").
	rwCtx := tctx
	rwCtx.Identity.Agent = "coordinator"
	rwPaths, err := projectpaths.NewProgramPaths(context.Background(), boundary, rwCtx, dir)
	testutil.FailErr(t, "rw program paths", err)
	rwPrep, err := searchOwners.Prepare(context.Background(), rwPaths, nil, commandprogram.OperationRequest{
		OperationID: "fzf",
		Argv:        commandprogram.Fields{{Value: "fzf"}, {Value: "--history"}, {Value: "hist.txt"}, {Value: "-f"}, {Value: "src"}},
		Environment: []string{},
	})
	testutil.FailErr(t, "prepare rw history", err)
	var rwOut strings.Builder
	rwRes, err := rwPrep.InvokeOwner(context.Background(), rwCtx, commandprogram.Streams{
		Input:  ioNopCloser("other/src.go\nsrc/a.go\n"),
		Output: &rwOut,
		Error:  &strings.Builder{},
	})
	testutil.FailErr(t, "invoke rw history", err)
	if rwRes.Status != 0 || rwOut.String() != "src/a.go\nother/src.go\n" {
		t.Fatalf("rw history result = status %d out %q, want ranked src/a.go then other/src.go", rwRes.Status, rwOut.String())
	}
	histData, err := os.ReadFile(filepath.Join(dir, "hist.txt"))
	testutil.FailErr(t, "read created hist.txt", err)
	if len(histData) != 0 {
		t.Fatalf("created hist.txt in filter mode = %q, want empty (0 bytes) matching fzf v0.73.1", string(histData))
	}

	// 4c. Existing history file is left unchanged in filter mode, and no-match returns status 1.
	testutil.FailErr(t, "seed hist.txt", os.WriteFile(filepath.Join(dir, "hist.txt"), []byte("previous\n"), 0o600))
	noMatchPrep, err := searchOwners.Prepare(context.Background(), rwPaths, nil, commandprogram.OperationRequest{
		OperationID: "fzf",
		Argv:        commandprogram.Fields{{Value: "fzf"}, {Value: "--history"}, {Value: "hist.txt"}, {Value: "-f"}, {Value: "zzz_nomatch"}},
		Environment: []string{},
	})
	testutil.FailErr(t, "prepare no-match history", err)
	noMatchRes, err := noMatchPrep.InvokeOwner(context.Background(), rwCtx, commandprogram.Streams{
		Input:  ioNopCloser("other/src.go\nsrc/a.go\n"),
		Output: &strings.Builder{},
		Error:  &strings.Builder{},
	})
	testutil.FailErr(t, "invoke no-match history", err)
	if noMatchRes.Status != 1 {
		t.Fatalf("no-match filter history status = %d, want 1", noMatchRes.Status)
	}
	histData, err = os.ReadFile(filepath.Join(dir, "hist.txt"))
	testutil.FailErr(t, "read unchanged hist.txt", err)
	if string(histData) != "previous\n" {
		t.Fatalf("existing hist.txt in filter mode = %q, want unchanged %q", string(histData), "previous\n")
	}
}

func TestFzfHistoryFailClosedConcurrentAndPostFailReceipt(t *testing.T) {
	t.Setenv("PATH", "")
	dir := t.TempDir()
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "coordinator", Tools: map[string]bool{"read": true, "write": true, "command": true, "terminal_open": true}},
	})
	searchOwners, err := search.NewOwners(native.ExecutionRevisions{Boundary: boundary}, nil, nil)
	testutil.FailErr(t, "new search owners", err)
	searchOwners.FzfEffect = &search.HostFzfEffectPort{}

	rwCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-hist-safe", ProjectID: "proj-hist-safe", Agent: "coordinator"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}, SourceWorkspaceKind: api.SourceWorkspaceKindProject},
	}
	rwPaths, err := projectpaths.NewProgramPaths(context.Background(), boundary, rwCtx, dir)
	testutil.FailErr(t, "rw program paths", err)
	testutil.FailErr(t, "seed hist.txt", os.WriteFile(filepath.Join(dir, "hist.txt"), []byte("previous\n"), 0o600))

	// Denied read with write access fails closed and leaves existing history untouched.
	allowedDir := filepath.Join(dir, "allowed")
	testutil.FailErr(t, "mkdir allowed", os.MkdirAll(allowedDir, 0o755))
	writeOnlyBoundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "writeonly", Tools: map[string]bool{"read": true, "write": true, "command": true}, ReadGlobs: []string{"allowed", "allowed/**"}},
	})
	woCtx := rwCtx
	woCtx.Identity.Agent = "writeonly"
	woPaths, err := projectpaths.NewProgramPaths(context.Background(), writeOnlyBoundary, woCtx, allowedDir)
	testutil.FailErr(t, "write-only program paths", err)
	woAuth := fzfhost.NewHostAuthority(fzfhost.HostAuthorityConfig{
		ToolContext:  woCtx,
		Paths:        woPaths,
		AllowedRoot:  dir,
		Tool:         "fzf",
		WriteHistory: native.WriteFzfHistory,
	})
	if created, woErr := woAuth.EnsureHistoryFile(context.Background(), "../hist.txt"); woErr == nil || created {
		t.Fatalf("EnsureHistoryFile with denied read = (%v, %v), want refused", created, woErr)
	}
	if woErr := woAuth.AppendHistoryLine(t.Context(), "../hist.txt", "replacement", 1); woErr == nil {
		t.Fatal("append accepted denied history read")
	}
	histData, err := os.ReadFile(filepath.Join(dir, "hist.txt"))
	testutil.FailErr(t, "read hist.txt after denied read", err)
	if string(histData) != "previous\n" {
		t.Fatalf("hist.txt after denied-read refusal = %q, want unchanged %q", string(histData), "previous\n")
	}

	// Concurrent creation before commit does not overwrite the occupant.
	raceHist := filepath.Join(dir, "race.hist")
	raceAuth := fzfhost.NewHostAuthority(fzfhost.HostAuthorityConfig{
		ToolContext: rwCtx,
		Paths:       rwPaths,
		AllowedRoot: dir,
		Tool:        "fzf",
		WriteHistory: func(ctx context.Context, tc tools.ToolContext, w fzfhost.HistoryWrite) error {
			testutil.FailErr(t, "concurrent occupant", os.WriteFile(raceHist, []byte("concurrent-occupant\n"), 0o600))
			return native.WriteFzfHistory(ctx, tc, w)
		},
	})
	created, raceErr := raceAuth.EnsureHistoryFile(context.Background(), "race.hist")
	testutil.FailErr(t, "EnsureHistoryFile concurrent creation", raceErr)
	if created {
		t.Fatal("EnsureHistoryFile reported created=true when concurrent occupant won")
	}
	raceData, err := os.ReadFile(raceHist)
	testutil.FailErr(t, "read race.hist", err)
	if string(raceData) != "concurrent-occupant\n" {
		t.Fatalf("race.hist = %q, want preserved %q", string(raceData), "concurrent-occupant\n")
	}

	// Forced post-creation filter failure preserves EffectCompleted in the receipt
	// alongside the created file on disk.
	postFailPrep, err := searchOwners.Prepare(context.Background(), rwPaths, nil, commandprogram.OperationRequest{
		OperationID: "fzf",
		Argv:        commandprogram.Fields{{Value: "fzf"}, {Value: "--history"}, {Value: "postfail.hist"}, {Value: "-f"}, {Value: "src"}},
		Environment: []string{},
	})
	testutil.FailErr(t, "prepare post-creation failure", err)
	postFailRes, postFailErr := postFailPrep.InvokeOwner(context.Background(), rwCtx, commandprogram.Streams{
		Input:  failingReadCloser{err: errors.New("injected stream read failure")},
		Output: &strings.Builder{},
		Error:  &strings.Builder{},
	})
	if postFailErr == nil {
		t.Fatal("expected injected stream read failure from InvokeOwner")
	}
	// When EnsureHistoryFile created the file before filtering failed, inv.effects
	// is non-NoEffect so inv.settle(err) reports EffectUnknown (never NoEffect).
	if postFailRes.EffectCertainty != toolcontract.EffectUnknown {
		t.Fatalf("post-creation failure EffectCertainty = %q, want %q (not %q)", postFailRes.EffectCertainty, toolcontract.EffectUnknown, toolcontract.EffectNone)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "postfail.hist")); statErr != nil {
		t.Fatalf("expected postfail.hist created on disk before filter failure: %v", statErr)
	}
}

type failingReadCloser struct{ err error }

func (f failingReadCloser) Read([]byte) (int, error) { return 0, f.err }
func (f failingReadCloser) Close() error             { return nil }

// observeFzfListener keeps one accepted HTTP/1.1 connection open across
// revocation. Two complete responses prove reuse. Only the server can end
// the read side before cleanup. A different process can reuse the port.
func observeFzfListener(t *testing.T, addr string) func() {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	testutil.FailErr(t, "connect to active fzf listener", err)
	t.Cleanup(func() { _ = conn.Close() })
	in := bufio.NewReader(conn)
	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", nil)
		testutil.FailErr(t, "construct listener GET", err)
		testutil.FailErr(t, "send listener GET", req.Write(conn))
		resp, err := http.ReadResponse(in, req)
		testutil.FailErr(t, "read listener response", err)
		_, err = io.Copy(io.Discard, resp.Body)
		testutil.FailErr(t, "consume listener response", err)
		testutil.FailErr(t, "finish listener response", resp.Body.Close())
		if resp.StatusCode != http.StatusOK || resp.Close {
			t.Fatalf("live GET status=%d close=%t", resp.StatusCode, resp.Close)
		}
	}
	return func() {
		t.Helper()
		if b, err := in.ReadByte(); err != io.EOF {
			t.Fatalf("revoked listener returned byte %x, error %v, want EOF", b, err)
		}
	}
}

func TestHostAuthorityMidSessionRevocationAndChildReceipts(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o600))

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "coordinator", Tools: map[string]bool{"read": true, "write": true, "command": true, "terminal_open": true}},
	})
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-rev", ProjectID: "proj-rev", Agent: "coordinator"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
		Local:    tools.InvocationLocal{LocalListenGranted: true},
	}
	paths, err := projectpaths.NewProgramPaths(context.Background(), boundary, tctx, dir)
	testutil.FailErr(t, "program paths", err)

	var revoked atomic.Bool
	confReq, reject := tools.ConfineRequestForSpawn(context.Background(), tctx, nil)
	if reject != nil {
		t.Fatalf("ConfineRequestForSpawn: %v", reject)
	}
	confinement, _ := confine.DefaultConfinement(confReq)
	launch := lycexec.AgentLaunch(lycexec.LaunchAgentCommand, "terminal_open", confinement)
	launch.CurrentAuthority = func(context.Context) error {
		if revoked.Load() {
			return errors.New("action lease revoked mid-session")
		}
		return nil
	}

	// Verify fail-closed refusal when no confinement owner is present.
	unconfinedAuth := fzfhost.NewHostAuthority(fzfhost.HostAuthorityConfig{
		ToolContext: tctx,
		Paths:       paths,
		AllowedRoot: dir,
	})
	if _, _, _, unconfErr := unconfinedAuth.ExecCommand(context.Background(), "preview", "echo blocked", nil); unconfErr == nil {
		t.Fatal("expected FZF_EXEC_REFUSED when confinement owner is absent")
	}

	authCfg := fzfhost.HostAuthorityConfig{
		ToolContext: tctx,
		Paths:       paths,
		Launch:      launch,
		AllowedRoot: dir,
	}
	if confinement == nil {
		// Ephemeral Linux hosts with AppArmor userns restriction cannot build a
		// kernel userns confinement; inject a confined test runner so live
		// revocation, listener closure, and child receipts still execute.
		authCfg.ExecRunner = func(_ context.Context, _, cmd string, _ map[string]string) ([]byte, int, error) {
			return []byte("child_receipt_ok:" + cmd + "\n"), 0, nil
		}
	}
	hostAuth := fzfhost.NewHostAuthority(authCfg)

	// Start interactive session with live --listen and confined child execution.
	pty, err := fzfhost.StartSession(context.Background(), fzfhost.SessionConfig{
		Argv:          []string{"fzf", "--listen", "localhost:0", "--preview", "echo preview_ok"},
		Cwd:           dir,
		Env:           map[string]string{"PATH": "/usr/bin:/bin"},
		WinSize:       lycexec.WinSize{Cols: 80, Rows: 24},
		Input:         strings.NewReader("a.txt\n"),
		HostAuthority: hostAuth,
		Launch:        launch,
	})
	testutil.FailErr(t, "StartSession with HostAuthority", err)
	tempDir := pty.TempDir()

	// Execute one admitted child callback and confirm ChildReceipt is recorded.
	out, _, code, execErr := hostAuth.ExecCommand(context.Background(), "preview", "echo child_receipt_ok", map[string]string{"PATH": "/usr/bin:/bin"})
	testutil.FailErr(t, "admitted child exec", execErr)
	if code != 0 || !strings.Contains(string(out), "child_receipt_ok") {
		t.Fatalf("admitted child exec = code %d out %q", code, string(out))
	}

	addr := pty.Session().ListenAddr()
	if addr == "" {
		t.Fatal("expected active listen address before revocation")
	}

	requireClosed := observeFzfListener(t, addr)

	// Revoke live authority mid-session: next callback must refuse, cancel session, and close listener.
	revoked.Store(true)
	_, _, _, revExecErr := hostAuth.ExecCommand(context.Background(), "execute", "echo should_not_run", map[string]string{"PATH": "/usr/bin:/bin"})
	var ref *fzfhost.RefusalError
	if !errors.As(revExecErr, &ref) || ref.Code != policycode.FzfAuthorityRevoked {
		t.Fatalf("post-revocation child exec = %v, want FZF_AUTHORITY_REVOKED", revExecErr)
	}

	code, waitErr := pty.Session().Wait()
	if code != 130 || waitErr != nil {
		t.Fatalf("revoked session = %d, %v", code, waitErr)
	}
	requireClosed()

	// Confirm ChildReceipts recorded both the allowed child and the post-revocation refusal.
	receipts := hostAuth.ChildReceipts()
	hasAllowed, hasRefused := false, false
	for _, r := range receipts {
		if !r.Refused && r.ExitCode == 0 && r.StdoutBytes > 0 {
			hasAllowed = true
		}
		if r.Refused && r.Reason == "authority_revoked" {
			hasRefused = true
		}
	}
	if !hasAllowed || !hasRefused {
		t.Fatalf("expected both allowed and refused child receipts, got %+v", receipts)
	}

	_ = pty.Close()
	if _, statErr := os.Stat(tempDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected scoped tempDir %s removed on Close, stat err=%v", tempDir, statErr)
	}
}

func TestTerminalOpenNativeFzfLiveRevocationAndChildReceipts(t *testing.T) {
	t.Setenv("PATH", "")

	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	reg := tools.NewDefaultRegistry()

	dir := t.TempDir()
	testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(dir, "item.go"), []byte("package main\n"), 0o600))
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "coordinator", Tools: map[string]bool{"read": true, "write": true, "command": true, "terminal_open": true}},
	})

	// Reserve a concrete free loopback port so we can test both port-restricted
	// dynamic-port refusal AND live revocation at the real terminal_open entry.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "probe free port", err)
	freePort := probe.Addr().(*net.TCPAddr).Port
	testutil.FailErr(t, "close probe", probe.Close())

	var denials atomic.Int32
	var liveGranted atomic.Bool
	liveGranted.Store(true)
	var grantEnded watchers.Set
	var restrictPort atomic.Bool
	restrictPort.Store(true)

	liveListen := func(_ context.Context, _ tools.ToolContext) confine.LocalNetworkGrant {
		if !liveGranted.Load() {
			denials.Add(1)
			return confine.LocalNetworkGrant{}
		}
		if restrictPort.Load() {
			return confine.LocalNetworkGrant{Listen: true, ListenPorts: []uint16{uint16(freePort)}}
		}
		return confine.LocalNetworkGrant{Listen: true}
	}

	testutil.FailErr(t, "register terminal tools with live listen", native.RegisterTerminalSessionTools(
		reg, bg, terminal.WithBoundary(boundary), terminal.WithListenGrantOwner(terminal.ListenGrantOwner{Current: liveListen, Watch: grantEnded.Watch}),
	))

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-live-entry", ProjectID: "proj-live-entry", Agent: "coordinator"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
		Local:    tools.InvocationLocal{LocalListenGranted: true, LocalListenPorts: []uint16{uint16(freePort)}},
	}

	// 1. Dynamic port 0 is refused through real terminal_open when grant restricts ports.
	_, err = reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf --listen 127.0.0.1:0",
	}, tctx)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.FzfListenRefused || reject.Data["reason"] != "ephemeral_port_not_granted" {
		t.Fatalf("dynamic port 0 through terminal_open = %v, want FZF_LISTEN_REFUSED/ephemeral_port_not_granted", err)
	}

	// 2. Explicit granted port opens cleanly through real terminal_open, and child
	// receipts (including refused callbacks) are surfaced in tool output.
	openRaw, err := reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf --listen 127.0.0.1:" + strconv.Itoa(freePort) + " --bind 'ctrl-y:execute-silent(printf %s {})'",
	}, tctx)
	testutil.FailErr(t, "terminal_open fzf with live listen", err)
	var opened terminal.OpenResult
	testutil.FailErr(t, "unmarshal open", json.Unmarshal([]byte(openRaw), &opened))
	defer func() {
		_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": opened.ID}, tctx)
	}()

	// Trigger refused child callback (no confinement owner granted) through
	// terminal_send and verify ChildReceipts are exposed on SendResult JSON.
	sendRaw, err := reg.Run(context.Background(), terminal.SendToolName, map[string]any{
		"id":      opened.ID,
		"input":   "{Ctrl-Y}",
		"observe": "ack",
	}, tctx)
	testutil.FailErr(t, "terminal_send Ctrl-Y", err)
	var sent terminal.SendResult
	testutil.FailErr(t, "unmarshal send", json.Unmarshal([]byte(sendRaw), &sent))
	if len(sent.ChildReceipts) == 0 || !sent.ChildReceipts[0].Refused || sent.ChildReceipts[0].RefusalCode != "FZF_EXEC_REFUSED" || sent.ChildReceipts[0].Reason != "confinement_missing" {
		t.Fatalf("expected refused child receipt (FZF_EXEC_REFUSED/confinement_missing) in terminal_send output, got %+v", sent.ChildReceipts)
	}

	// Verify live listener responds to GET while granted.
	addr := "127.0.0.1:" + strconv.Itoa(freePort)
	requireClosed := observeFzfListener(t, addr)

	// 3. Revoke live listen grant mid-session: idle listener shuts down automatically.
	liveGranted.Store(false)
	grantEnded.Announce()
	// Settlement follows listener shutdown and PTY cleanup. A transient dial
	// failure or a different process reclaiming the port cannot prove revocation.
	code, stopped, err := bg.Lifecycle.Wait(t.Context(), tctx.Identity.SessionID, opened.ID)
	testutil.FailErr(t, "wait for revoked terminal", err)
	if stopped || code != 130 {
		t.Fatalf("revoked terminal exited %d, stopped=%v", code, stopped)
	}
	// No requests are in flight, so only the announcement asks.
	requireClosed()
	if got := denials.Load(); got != 1 {
		t.Fatalf("withdrawal asked %d times, want once", got)
	}
}

func TestTerminalOpenNativeFzfBoundedCursorAwareReceiptsAndRedaction(t *testing.T) {
	t.Setenv("PATH", "")

	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	reg := tools.NewDefaultRegistry()

	dir := t.TempDir()
	secretItem := "SUPER_SECRET_TOKEN_987654.txt"
	testutil.FailErr(t, "write secret-named fixture", os.WriteFile(filepath.Join(dir, secretItem), []byte("data\n"), 0o600))
	testutil.FailErr(t, "write second fixture", os.WriteFile(filepath.Join(dir, "other.txt"), []byte("data\n"), 0o600))

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "coordinator", Tools: map[string]bool{"read": true, "write": true, "command": true, "terminal_open": true}},
	})
	testutil.FailErr(t, "register terminal tools", native.RegisterTerminalSessionTools(reg, bg, terminal.WithBoundary(boundary)))

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-bounds", ProjectID: "proj-bounds", Agent: "coordinator"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
	}

	// Open fzf with a preview callback whose expanded command includes the
	// sensitive placeholder filename and a read-only refusal so every focus
	// move records a structured child receipt without spawning external shells.
	tctx.Source.ReadOnly = true
	openRaw, err := reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": "fzf --preview 'cat {}'",
		"observe": "ack",
	}, tctx)
	testutil.FailErr(t, "terminal_open long preview session", err)
	var opened terminal.OpenResult
	testutil.FailErr(t, "unmarshal open", json.Unmarshal([]byte(openRaw), &opened))
	defer func() {
		_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": opened.ID}, tctx)
	}()

	// Drive more preview runs than bgprocess.MaxPTYChildReceipts (32) by toggling focus.
	totalMoves := bgprocess.MaxPTYChildReceipts + 10
	for i := range totalMoves {
		key := "{Down}"
		if i%2 == 1 {
			key = "{Up}"
		}
		_, sendErr := reg.Run(context.Background(), terminal.SendToolName, map[string]any{
			"id":      opened.ID,
			"input":   key,
			"observe": "ack",
		}, tctx)
		testutil.FailErr(t, "terminal_send focus move", sendErr)
	}

	// Record a burst directly via the ring buffer before a single terminal_read
	// to verify bounded retention + truncation + cursor-aware drain under a small max_bytes.
	for range bgprocess.MaxPTYChildReceipts + 5 {
		bg.Terminal.RecordPTYChildReceipt(tctx.Identity.SessionID, opened.ID, bgprocess.PTYChildReceipt{
			Kind:        "preview",
			Refused:     true,
			RefusalCode: "FZF_EXEC_REFUSED",
			Reason:      "read_only_session",
		})
	}

	read1Raw, err := reg.Run(context.Background(), terminal.ReadToolName, map[string]any{
		"id":         opened.ID,
		"idle_ms":    50.0,
		"timeout_ms": 500.0,
		"max_bytes":  1024.0,
	}, tctx)
	testutil.FailErr(t, "first terminal_read", err)
	var read1 terminal.TerminalReadResult
	testutil.FailErr(t, "unmarshal read1", json.Unmarshal([]byte(read1Raw), &read1))
	receipts1JSON, err := json.Marshal(read1.ChildReceipts)
	testutil.FailErr(t, "marshal read1 child receipts", err)
	if strings.Contains(string(receipts1JSON), secretItem) {
		t.Fatalf("sensitive placeholder value %q leaked into child_receipts: %s", secretItem, receipts1JSON)
	}
	if len(read1.ChildReceipts) > bgprocess.MaxPTYChildReceipts {
		t.Fatalf("retained child receipts = %d, exceeds cap %d", len(read1.ChildReceipts), bgprocess.MaxPTYChildReceipts)
	}
	if !read1.ChildReceiptsTruncated || read1.ChildReceiptsTotal < bgprocess.MaxPTYChildReceipts+5 {
		t.Fatalf("expected truncated=true and total>=%d, got truncated=%v total=%d", bgprocess.MaxPTYChildReceipts+5, read1.ChildReceiptsTruncated, read1.ChildReceiptsTotal)
	}

	// Second terminal_read without new child runs must NOT re-emit prior history.
	read2Raw, err := reg.Run(context.Background(), terminal.ReadToolName, map[string]any{
		"id":         opened.ID,
		"idle_ms":    50.0,
		"timeout_ms": 500.0,
		"max_bytes":  1024.0,
	}, tctx)
	testutil.FailErr(t, "second terminal_read", err)
	var read2 terminal.TerminalReadResult
	testutil.FailErr(t, "unmarshal read2", json.Unmarshal([]byte(read2Raw), &read2))
	if len(read2.ChildReceipts) != 0 {
		t.Fatalf("repeat terminal_read re-emitted %d prior receipts, want 0", len(read2.ChildReceipts))
	}

	// One new preview trigger -> third terminal_read returns only that 1 new receipt.
	bg.Terminal.RecordPTYChildReceipt(tctx.Identity.SessionID, opened.ID, bgprocess.PTYChildReceipt{
		Kind:        "preview",
		ExitCode:    0,
		StdoutBytes: 12,
	})
	read3Raw, err := reg.Run(context.Background(), terminal.ReadToolName, map[string]any{
		"id":         opened.ID,
		"idle_ms":    50.0,
		"timeout_ms": 500.0,
		"max_bytes":  1024.0,
	}, tctx)
	testutil.FailErr(t, "third terminal_read", err)
	var read3 terminal.TerminalReadResult
	testutil.FailErr(t, "unmarshal read3", json.Unmarshal([]byte(read3Raw), &read3))
	if len(read3.ChildReceipts) != 1 || read3.ChildReceipts[0].Kind != "preview" || read3.ChildReceipts[0].StdoutBytes != 12 {
		t.Fatalf("third terminal_read receipts = %+v, want 1 new preview receipt", read3.ChildReceipts)
	}
	receipts3JSON, err := json.Marshal(read3.ChildReceipts)
	testutil.FailErr(t, "marshal read3 child receipts", err)
	if strings.Contains(string(receipts3JSON), secretItem) {
		t.Fatalf("sensitive placeholder value %q leaked into third child_receipts: %s", secretItem, receipts3JSON)
	}
}

type primaryMutations struct {
	mu    sync.Mutex
	paths []string
}

func (m *primaryMutations) RecordPrimaryMutation(_ context.Context, sessionID, rootID, relPath string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paths = append(m.paths, sessionID+":"+rootID+":"+relPath)
}

func (m *primaryMutations) recorded() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.paths)
}

// acceptFzfQuery runs one terminal fzf session to an accepted query and
// returns its exit code and every child receipt the session reported.
func acceptFzfQuery(t *testing.T, reg *tools.DefaultRegistry, tctx tools.ToolContext, command, query string) (int, []bgprocess.PTYChildReceipt) {
	t.Helper()
	run := func(tool string, args map[string]any, out any) {
		t.Helper()
		raw, err := reg.Run(context.Background(), tool, args, tctx)
		testutil.FailErr(t, tool, err)
		testutil.FailErr(t, "decode "+tool, json.Unmarshal([]byte(raw), out))
	}
	var opened terminal.OpenResult
	run(terminal.OpenToolName, map[string]any{"command": command}, &opened)
	receipts := slices.Clone(opened.ChildReceipts)
	for _, input := range []string{query, "{Enter}"} {
		var sent terminal.SendResult
		run(terminal.SendToolName, map[string]any{"id": opened.ID, "input": input, "observe": "ack"}, &sent)
		receipts = append(receipts, sent.ChildReceipts...)
	}
	for range 50 {
		var read terminal.TerminalReadResult
		run(terminal.ReadToolName, map[string]any{"id": opened.ID, "idle_ms": 100.0, "timeout_ms": 2000.0}, &read)
		receipts = append(receipts, read.ChildReceipts...)
		if read.ExitCode != nil {
			return *read.ExitCode, receipts
		}
	}
	t.Fatalf("%s did not exit after accepting %q", command, query)
	return 0, nil
}

func TestTerminalFzfHistoryPublishesThroughTheWriteDoor(t *testing.T) {
	t.Setenv("PATH", "")
	outer := t.TempDir()
	dir := filepath.Join(outer, "project")
	testutil.FailErr(t, "mkdir history", os.MkdirAll(filepath.Join(dir, "history"), 0o755))
	for _, name := range []string{"alpha.go", "beta.go", "crossbar.go"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), []byte("package main\n"), 0o600))
	}
	seeds := map[string]string{
		filepath.Join(dir, "history", "fzf.hist"): "older\n",
		filepath.Join(dir, "denied.hist"):         "kept\n",
		filepath.Join(outer, "outside.hist"):      "outside\n",
	}
	for path, content := range seeds {
		testutil.FailErr(t, "seed "+path, os.WriteFile(path, []byte(content), 0o600))
	}

	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	reg := tools.NewDefaultRegistry()
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "scoped", Tools: map[string]bool{"read": true, "write": true, "command": true, "terminal_open": true}, WriteGlobs: []string{"history/**"}},
	})
	testutil.FailErr(t, "register terminal tools", native.RegisterTerminalSessionTools(reg, bg, terminal.WithBoundary(boundary)))
	mutations := &primaryMutations{}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-history", ProjectID: "proj-history", Agent: "scoped"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source: tools.InvocationSource{
			Roots:               []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}},
			MutationRecorder:    mutations,
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
		},
	}
	readHistory := func(path string) (string, os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		testutil.FailErr(t, "stat "+path, err)
		data, err := os.ReadFile(path)
		testutil.FailErr(t, "read "+path, err)
		return string(data), info.Mode().Perm()
	}

	t.Run("an authorized history file gains the accepted query", func(t *testing.T) {
		code, receipts := acceptFzfQuery(t, reg, tctx, "fzf --history history/fzf.hist", "crsbr")
		if code != 0 || len(receipts) != 0 {
			t.Fatalf("accept = exit %d receipts %+v", code, receipts)
		}
		if got, mode := readHistory(filepath.Join(dir, "history", "fzf.hist")); got != "older\ncrsbr\n" || mode != 0o600 {
			t.Fatalf("history = %q mode %v", got, mode)
		}
	})
	t.Run("a missing authorized history file is created with fzf's mode", func(t *testing.T) {
		code, receipts := acceptFzfQuery(t, reg, tctx, "fzf --history history/new.hist", "alp")
		if code != 0 || len(receipts) != 0 {
			t.Fatalf("accept = exit %d receipts %+v", code, receipts)
		}
		if got, mode := readHistory(filepath.Join(dir, "history", "new.hist")); got != "alp\n" || mode != 0o600 {
			t.Fatalf("history = %q mode %v", got, mode)
		}
	})
	t.Run("a history file outside write scope is refused at the door", func(t *testing.T) {
		code, receipts := acceptFzfQuery(t, reg, tctx, "fzf --history denied.hist", "beta")
		want := []bgprocess.PTYChildReceipt{{Kind: "history", Refused: true, RefusalCode: "WRITE_SCOPE_DENIED", Reason: "host_refused"}}
		if code != 0 || !slices.Equal(receipts, want) {
			t.Fatalf("refused accept = exit %d receipts %+v", code, receipts)
		}
	})
	t.Run("a history file outside the root refuses the session", func(t *testing.T) {
		_, err := reg.Run(context.Background(), terminal.OpenToolName, map[string]any{"command": "fzf --history ../outside.hist"}, tctx)
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.FzfHistoryRefused {
			t.Fatalf("outside history = %v", err)
		}
	})

	for path, content := range seeds {
		if path == filepath.Join(dir, "history", "fzf.hist") {
			continue
		}
		if got, _ := readHistory(path); got != content {
			t.Fatalf("refused history %s became %q", path, got)
		}
	}
	want := []string{"sess-history:main:history/fzf.hist", "sess-history:main:history/new.hist"}
	if got := mutations.recorded(); !slices.Equal(got, want) {
		t.Fatalf("attributed mutations = %q, want %q", got, want)
	}
}
