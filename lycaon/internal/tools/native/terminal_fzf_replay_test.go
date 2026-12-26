//go:build darwin || linux

package native_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
)

func quoteFzfArgs(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(out, " ")
}

// TestFzfRecordedSessionsUnderConfinement replays every recorded pty_interactive
// fzf oracle through terminal_open under real OS confinement without fixed sleeps.
func TestFzfRecordedSessionsUnderConfinement(t *testing.T) {
	confine.EnableAutoConfine()
	testutil.RequireConfinement(t, confine.Available())
	if !confine.Enforcing() {
		t.Fatal("confinement is not enforcing")
	}
	_, err := confine.StartEgressBroker(t.TempDir(), net.Listen)
	testutil.FailErr(t, "start egress broker", err)

	inv, err := programtest.LoadUpstreamOracles()
	testutil.FailErr(t, "load upstream oracles", err)

	var sessions []programtest.UpstreamOracleCase
	for _, o := range inv.Oracles {
		if o.Command == "fzf" && o.ExerciseKind == "pty_interactive" {
			sessions = append(sessions, o)
		}
	}
	if len(sessions) < 10 {
		t.Fatalf("found %d pty_interactive fzf oracles, want >= 10", len(sessions))
	}

	for _, oracle := range sessions {
		t.Run(oracle.ID, func(t *testing.T) {
			stdinBytes, err := hex.DecodeString(oracle.StdinHex)
			testutil.FailErr(t, "decode stdin", err)
			keyBytes, err := hex.DecodeString(oracle.PtyKeysHex)
			testutil.FailErr(t, "decode pty keys", err)
			wantStdoutBytes, err := hex.DecodeString(oracle.StdoutHex)
			testutil.FailErr(t, "decode stdout", err)

			dir := t.TempDir()
			testutil.FailErr(t, "write input", os.WriteFile(filepath.Join(dir, "input.txt"), stdinBytes, 0o600))

			bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
			bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
			reg := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register terminal tools", native.RegisterTerminalSessionTools(reg, bg))

			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "fzf-replay-" + oracle.ID, ProjectID: "fzf-replay"},
				Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
				Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
			}
			env := map[string]any{
				"FZF_DEFAULT_COMMAND": "cat input.txt",
				"FZF_DEFAULT_OPTS":    "",
				"SHELL":               "/bin/sh",
			}
			cmd := "fzf " + quoteFzfArgs(oracle.Argv)
			raw, err := reg.Run(t.Context(), terminal.OpenToolName, map[string]any{
				"command": cmd,
				"observe": "ack",
				"env":     env,
				"winsize": map[string]any{"cols": 80.0, "rows": 24.0},
			}, tctx)
			testutil.FailErr(t, "terminal_open", err)

			var opened terminal.OpenResult
			testutil.FailErr(t, "unmarshal open", json.Unmarshal([]byte(raw), &opened))
			t.Cleanup(func() {
				_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": opened.ID}, tctx)
			})

			snapshot := func() string {
				rawSnap, err := reg.Run(t.Context(), terminal.SnapshotToolName, map[string]any{"id": opened.ID}, tctx)
				if err != nil {
					return ""
				}
				var snap terminal.SnapshotResult
				if err := json.Unmarshal([]byte(rawSnap), &snap); err != nil {
					return ""
				}
				return strings.Join(snap.Snapshot.Lines, "\n")
			}

			// Wait for fzf to render the initial 3 items before sending keys.
			testutil.WaitFor(t, "fzf renders initial list", func() bool {
				s := snapshot()
				return strings.Contains(s, "3/3") && strings.Contains(s, "alpha.go")
			})

			if len(keyBytes) > 1 && keyBytes[len(keyBytes)-1] == '\r' {
				prefix := keyBytes[:len(keyBytes)-1]
				_, err = bg.Terminal.WritePTYCount(tctx.Identity.SessionID, opened.ID, prefix)
				testutil.FailErr(t, "write prefix keys", err)
				wantScreen := strings.TrimSpace(string(wantStdoutBytes))
				if firstLine, _, ok := strings.Cut(wantScreen, "\n"); ok {
					wantScreen = firstLine
				}
				testutil.WaitFor(t, "fzf reflects key action before enter", func() bool {
					s := snapshot()
					if wantScreen == "reloaded_item.go" {
						return strings.Contains(s, "reloaded_item.go")
					}
					return strings.Contains(s, "1/3") && strings.Contains(s, wantScreen)
				})
				_, err = bg.Terminal.WritePTYCount(tctx.Identity.SessionID, opened.ID, []byte{'\r'})
				testutil.FailErr(t, "write enter", err)
			} else {
				_, err = bg.Terminal.WritePTYCount(tctx.Identity.SessionID, opened.ID, keyBytes)
				testutil.FailErr(t, "write keys", err)
			}

			var exitCode int
			var output strings.Builder
			testutil.WaitFor(t, "fzf exits", func() bool {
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
				if res.Text != "" {
					output.WriteString(res.Text)
				}
				if res.ExitCode != nil {
					exitCode = *res.ExitCode
					return true
				}
				return false
			})

			if exitCode != oracle.Status {
				t.Fatalf("exit code = %d, want %d (output=%q)", exitCode, oracle.Status, output.String())
			}
			wantText := strings.TrimSpace(string(wantStdoutBytes))
			if wantText != "" {
				got := output.String()
				for _, line := range strings.Split(wantText, "\n") {
					if !strings.Contains(got, line) {
						t.Fatalf("output missing expected selection %q:\n%s", line, got)
					}
				}
			}
		})
	}
}
