//go:build darwin || linux

package native_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
)

func newFzfTerminalFixture(t *testing.T, dir string, localListen bool, listenPorts []uint16) (*tools.DefaultRegistry, *bgprocess.Registry, tools.ToolContext) {
	t.Helper()
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register terminal tools", native.RegisterTerminalSessionTools(reg, bg))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "fzf-term-" + t.Name(), ProjectID: "fzf-term"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
		Local: tools.InvocationLocal{
			LocalListenGranted: localListen,
			LocalListenPorts:   listenPorts,
		},
	}
	return reg, bg, tctx
}

// TestTerminalFzfDecision216HelpAndRefusedOptions verifies that in a terminal:
//   - --help prints the catalog help text
//   - each of the six refused options is rejected by name with COMMAND_OPTION_UNSUPPORTED.
func TestTerminalFzfDecision216HelpAndRefusedOptions(t *testing.T) {
	dir := t.TempDir()
	reg, _, tctx := newFzfTerminalFixture(t, dir, false, nil)

	for _, tc := range []struct {
		name   string
		cmd    string
		option string
	}{
		{name: "profile-cpu", cmd: "fzf --profile-cpu cpu.out", option: "--profile-cpu"},
		{name: "profile-mem", cmd: "fzf --profile-mem mem.out", option: "--profile-mem"},
		{name: "profile-block", cmd: "fzf --profile-block block.out", option: "--profile-block"},
		{name: "profile-mutex", cmd: "fzf --profile-mutex mutex.out", option: "--profile-mutex"},
		{name: "bench", cmd: "fzf --bench 1s", option: "--bench"},
		{name: "man", cmd: "fzf --man", option: "--man"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := reg.Run(t.Context(), terminal.OpenToolName, map[string]any{
				"command": tc.cmd,
				"observe": "ack",
			}, tctx)
			rej := toolrejection.AsToolReject(err)
			if rej == nil || rej.Code != policycode.CommandOptionUnsupported {
				t.Fatalf("command %q err = %v, want %s", tc.cmd, err, policycode.CommandOptionUnsupported)
			}
			if got, _ := rej.Data["word"].(string); got != tc.option {
				t.Fatalf("command %q rejected option = %q, want %q", tc.cmd, got, tc.option)
			}
		})
	}

	t.Run("help prints catalog help", func(t *testing.T) {
		catalog, err := toolcontract.LanguageV1()
		testutil.FailErr(t, "load catalog", err)
		var wantHelp string
		for _, c := range catalog.Commands {
			if c.Name == "fzf" {
				wantHelp = c.Help()
				break
			}
		}
		if wantHelp == "" {
			t.Fatal("fzf catalog help is empty")
		}
		raw, err := reg.Run(t.Context(), terminal.OpenToolName, map[string]any{
			"command": "fzf --help",
			"observe": "ack",
		}, tctx)
		testutil.FailErr(t, "terminal_open --help", err)
		var opened terminal.OpenResult
		testutil.FailErr(t, "unmarshal open", json.Unmarshal([]byte(raw), &opened))
		t.Cleanup(func() {
			_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": opened.ID}, tctx)
		})

		var out strings.Builder
		var exitCode int
		testutil.WaitFor(t, "fzf --help exits", func() bool {
			rawRead, err := reg.Run(t.Context(), terminal.ReadToolName, map[string]any{
				"id":         opened.ID,
				"idle_ms":    50.0,
				"timeout_ms": 200.0,
			}, tctx)
			if err != nil {
				return false
			}
			var res terminal.TerminalReadResult
			if err := json.Unmarshal([]byte(rawRead), &res); err != nil {
				return false
			}
			out.WriteString(res.Text)
			if res.ExitCode != nil {
				exitCode = *res.ExitCode
				return true
			}
			return false
		})
		if exitCode != 0 {
			t.Fatalf("fzf --help exit = %d, want 0 (out=%q)", exitCode, out.String())
		}
		firstLine, _, _ := strings.Cut(strings.TrimSpace(wantHelp), "\n")
		if !strings.Contains(out.String(), firstLine) {
			t.Fatalf("fzf --help output did not contain catalog help line %q:\n%s", firstLine, out.String())
		}
	})
}

func freeLoopbackPort(t *testing.T) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "allocate loopback port", err)
	port := uint16(ln.Addr().(*net.TCPAddr).Port) //nolint:gosec // Port comes from net.Listen on loopback.
	testutil.FailErr(t, "release probe port", ln.Close())
	return port
}

// TestTerminalFzfListenClosesWithTerminal verifies that under confinement:
//   - with local-listen permission, fzf --listen binds loopback while open and stops accepting once terminal_close runs
//   - without local-listen permission, fzf --listen cannot accept connections under confinement.
func TestTerminalFzfListenClosesWithTerminal(t *testing.T) {
	confine.EnableAutoConfine()
	testutil.RequireConfinement(t, confine.Available())
	_, err := confine.StartEgressBroker(t.TempDir(), net.Listen)
	testutil.FailErr(t, "start egress broker", err)

	dir := t.TempDir()
	testutil.FailErr(t, "write input", os.WriteFile(filepath.Join(dir, "input.txt"), []byte("alpha.go\nbeta.go\n"), 0o600))
	env := map[string]any{"FZF_DEFAULT_COMMAND": "cat input.txt", "FZF_DEFAULT_OPTS": "", "SHELL": "/bin/sh"}
	client := &http.Client{Timeout: 300 * time.Millisecond}

	t.Run("granted listener closes when terminal closes", func(t *testing.T) {
		port := freeLoopbackPort(t)
		reg, _, tctx := newFzfTerminalFixture(t, dir, true, []uint16{port})
		raw, err := reg.Run(t.Context(), terminal.OpenToolName, map[string]any{
			"command": fmt.Sprintf("fzf --no-mouse --listen 127.0.0.1:%d", port),
			"observe": "ack",
			"env":     env,
		}, tctx)
		testutil.FailErr(t, "terminal_open --listen", err)
		var opened terminal.OpenResult
		testutil.FailErr(t, "unmarshal open", json.Unmarshal([]byte(raw), &opened))
		t.Cleanup(func() {
			_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": opened.ID}, tctx)
		})

		url := fmt.Sprintf("http://127.0.0.1:%d", port)
		testutil.WaitFor(t, "fzf listener responds", func() bool {
			resp, err := client.Get(url)
			if err != nil {
				return false
			}
			_ = resp.Body.Close()
			return resp.StatusCode == http.StatusOK
		})

		_, err = reg.Run(t.Context(), terminal.CloseToolName, map[string]any{"id": opened.ID}, tctx)
		testutil.FailErr(t, "terminal_close", err)

		testutil.WaitFor(t, "fzf listener stops after terminal_close", func() bool {
			resp, err := client.Get(url)
			if err != nil {
				return true
			}
			_ = resp.Body.Close()
			return false
		})
	})

	t.Run("denied without local-listen grant", func(t *testing.T) {
		port := freeLoopbackPort(t)
		reg, _, tctx := newFzfTerminalFixture(t, dir, false, nil)
		raw, err := reg.Run(t.Context(), terminal.OpenToolName, map[string]any{
			"command": fmt.Sprintf("fzf --no-mouse --listen 127.0.0.1:%d", port),
			"observe": "ack",
			"env":     env,
		}, tctx)
		if err != nil {
			return // refused at open
		}
		var opened terminal.OpenResult
		testutil.FailErr(t, "unmarshal open", json.Unmarshal([]byte(raw), &opened))
		t.Cleanup(func() {
			_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": opened.ID}, tctx)
		})

		url := fmt.Sprintf("http://127.0.0.1:%d", port)
		var out strings.Builder
		testutil.WaitFor(t, "fzf exits or renders without exposing host listener", func() bool {
			rawRead, err := reg.Run(t.Context(), terminal.ReadToolName, map[string]any{
				"id":         opened.ID,
				"idle_ms":    50.0,
				"timeout_ms": 200.0,
			}, tctx)
			if err != nil {
				return false
			}
			var res terminal.TerminalReadResult
			if err := json.Unmarshal([]byte(rawRead), &res); err != nil {
				return false
			}
			out.WriteString(res.Text)
			return res.ExitCode != nil || strings.Contains(out.String(), "alpha.go")
		})
		if resp, err := client.Get(url); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("fzf listener at %s responded with status %d without local-listen grant", url, resp.StatusCode)
		}
	})
}
