package native

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTerminalSnapshotAltScreenGrid(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	bg := nativefixture.BackgroundRegistry(t)
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register", RegisterTerminalSessionTools(reg, bg))

	dir := t.TempDir()
	script := filepath.Join(dir, "alt.sh")
	body := "#!/bin/sh\n" +
		"printf '\\033[?1049h\\033[H\\033[2J'\n" +
		"printf 'TITLE-ROW\\n'\n" +
		"printf 'BODY-ROW\\n'\n" +
		"IFS= read -r _\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		testutil.FailErr(t, "write script", err)
	}
	out := &tools.ToolInvocationOut{}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess",
			ProjectID: "proj"},
		Source:  tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
		Effects: tools.InvocationEffects{Out: out},
	}
	openRaw, err := reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": script,
		"winsize": map[string]any{"cols": 80.0, "rows": 24.0},
	}, tctx)
	testutil.FailErr(t, "terminal_open", err)
	var opened terminal.OpenResult
	testutil.FailErr(t, "unmarshal open", json.Unmarshal([]byte(openRaw), &opened))
	handle := opened.ID
	defer func() {
		_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": handle}, tctx)
	}()

	// Advance the read cursor first — snapshot must still return the full grid.
	_, err = reg.Run(context.Background(), terminal.ReadToolName, map[string]any{
		"id": handle, "idle_ms": 150.0, "timeout_ms": 2000.0,
	}, tctx)
	testutil.FailErr(t, "terminal_read settle", err)

	raw1, err := reg.Run(context.Background(), terminal.SnapshotToolName, map[string]any{
		"id": handle, "idle_ms": 150.0, "timeout_ms": 2000.0, "caption": "TUI",
	}, tctx)
	testutil.FailErr(t, "terminal_snapshot 1", err)
	var snap1 terminal.SnapshotResult
	testutil.FailErr(t, "unmarshal snap1", json.Unmarshal([]byte(raw1), &snap1))
	if snap1.Surface != "tui" {
		t.Fatalf("surface = %q want tui", snap1.Surface)
	}
	if !snap1.State.AltScreen {
		t.Fatal("expected alt_screen")
	}
	if snap1.Snapshot.Cols != 80 || snap1.Snapshot.Rows != 24 {
		t.Fatalf("grid winsize = %dx%d", snap1.Snapshot.Cols, snap1.Snapshot.Rows)
	}
	if len(snap1.Snapshot.Lines) != 24 {
		t.Fatalf("lines = %d", len(snap1.Snapshot.Lines))
	}
	if !strings.HasPrefix(strings.TrimRight(snap1.Snapshot.Lines[0], " "), "TITLE-ROW") {
		t.Fatalf("line0 = %q", snap1.Snapshot.Lines[0])
	}
	if !strings.HasPrefix(strings.TrimRight(snap1.Snapshot.Lines[1], " "), "BODY-ROW") {
		t.Fatalf("line1 = %q", snap1.Snapshot.Lines[1])
	}
	if snap1.Caption != "TUI" {
		t.Fatalf("caption = %q", snap1.Caption)
	}
	if out.Visual == nil || out.Visual.Source != api.VisualArtifactSourceCapture {
		t.Fatalf("expected capture visual artifact, got %#v", out.Visual)
	}
	if len(out.Visual.Bytes) == 0 || !strings.HasPrefix(out.Visual.Mime, "image/") {
		t.Fatalf("visual mime/bytes = %q/%d", out.Visual.Mime, len(out.Visual.Bytes))
	}
	if snap1.Mime == "" || snap1.Width <= 0 || snap1.Height <= 0 {
		t.Fatalf("content artifact fields mime=%q %dx%d", snap1.Mime, snap1.Width, snap1.Height)
	}

	raw2, err := reg.Run(context.Background(), terminal.SnapshotToolName, map[string]any{
		"id": handle, "idle_ms": 50.0, "timeout_ms": 2000.0,
	}, tctx)
	testutil.FailErr(t, "terminal_snapshot 2", err)
	var snap2 terminal.SnapshotResult
	testutil.FailErr(t, "unmarshal snap2", json.Unmarshal([]byte(raw2), &snap2))
	b1, _ := json.Marshal(snap1.Snapshot)
	b2, _ := json.Marshal(snap2.Snapshot)
	if string(b1) != string(b2) {
		t.Fatalf("non-deterministic snapshot grids:\n%s\n%s", b1, b2)
	}

	// Coexist with read — send Enter and still get a non-hanging next read.
	_, err = reg.Run(context.Background(), terminal.SendToolName, map[string]any{
		"id": handle, "input": "{Enter}",
	}, tctx)
	testutil.FailErr(t, "terminal_send", err)
	_, err = reg.Run(context.Background(), terminal.ReadToolName, map[string]any{
		"id": handle, "idle_ms": 100.0, "timeout_ms": 2000.0,
	}, tctx)
	testutil.FailErr(t, "terminal_read after snapshot", err)
}

func TestTerminalScreenReportsObservedExitStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	for _, tc := range []struct {
		name, script string
		running      bool
		code         int
	}{
		{"success", "exit 0", false, 0},
		{"failure", "exit 7", false, 7},
		{"running", "printf ready; IFS= read -r value; exit 7", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bg := nativefixture.BackgroundRegistry(t)
			reg := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register terminal tools", RegisterTerminalSessionTools(reg, bg))
			dir := t.TempDir()
			script := filepath.Join(dir, "status.sh")
			testutil.FailErr(t, "write status script", os.WriteFile(script, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700))
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "status", ProjectID: "project"},
				Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
				Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			}
			raw, err := reg.Run(t.Context(), terminal.OpenToolName, map[string]any{"command": script}, tctx)
			testutil.FailErr(t, "open status terminal", err)
			var handle struct {
				ID string `json:"id"`
			}
			check := func(raw string) {
				t.Helper()
				var result struct {
					ID    string `json:"id"`
					State struct {
						Running  bool `json:"running"`
						ExitCode *int `json:"exit_code"`
					} `json:"state"`
				}
				testutil.FailErr(t, "decode terminal state", json.Unmarshal([]byte(raw), &result))
				if result.State.Running != tc.running || (tc.running && result.State.ExitCode != nil) || (!tc.running && (result.State.ExitCode == nil || *result.State.ExitCode != tc.code)) {
					t.Fatalf("terminal state = %+v, want running=%v exit=%d", result.State, tc.running, tc.code)
				}
			}
			// Decode the handle before assertions so even a failing test closes its process.
			testutil.FailErr(t, "decode terminal handle", json.Unmarshal([]byte(raw), &handle))
			defer func() {
				_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": handle.ID}, tctx)
			}()
			check(raw)
			raw, err = reg.Run(t.Context(), terminal.SnapshotToolName, map[string]any{"id": handle.ID}, tctx)
			testutil.FailErr(t, "snapshot status terminal", err)
			check(raw)
			if tc.running {
				raw, err = reg.Run(t.Context(), terminal.SendToolName, map[string]any{"id": handle.ID, "input": "done{Enter}"}, tctx)
				testutil.FailErr(t, "finish interactive terminal", err)
				tc.running, tc.code = false, 7
				check(raw)
			}
		})
	}
}

func TestTerminalScreenReportsOutputSettled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	bg := nativefixture.BackgroundRegistry(t)
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register terminal tools", RegisterTerminalSessionTools(reg, bg))

	dir := t.TempDir()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "settled", ProjectID: "project"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	assertScreenSettled := func(t *testing.T, label, raw string, want bool) {
		t.Helper()
		var res struct {
			State struct {
				OutputSettled *bool `json:"output_settled"`
				Running       bool  `json:"running"`
			} `json:"state"`
		}
		testutil.FailErr(t, "decode "+label, json.Unmarshal([]byte(raw), &res))
		if res.State.OutputSettled == nil {
			t.Fatalf("%s missing state.output_settled in %s", label, raw)
		}
		if *res.State.OutputSettled != want {
			t.Fatalf("%s state.output_settled = %v, want %v (running=%v)", label, *res.State.OutputSettled, want, res.State.Running)
		}
	}
	assertReadSettled := func(t *testing.T, label, raw string, want bool) {
		t.Helper()
		var res struct {
			OutputSettled *bool `json:"output_settled"`
			Running       bool  `json:"running"`
		}
		testutil.FailErr(t, "decode "+label, json.Unmarshal([]byte(raw), &res))
		if res.OutputSettled == nil {
			t.Fatalf("%s missing output_settled in %s", label, raw)
		}
		if *res.OutputSettled != want {
			t.Fatalf("%s output_settled = %v, want %v (running=%v)", label, *res.OutputSettled, want, res.Running)
		}
	}

	t.Run("settled_program", func(t *testing.T) {
		script := filepath.Join(dir, "settled.sh")
		body := "#!/bin/sh\nprintf 'READY\\n'\nIFS= read -r line\nprintf 'ECHO:%s\\n' \"$line\"\nIFS= read -r _\n"
		testutil.FailErr(t, "write settled script", os.WriteFile(script, []byte(body), 0o700))

		openRaw, err := reg.Run(t.Context(), terminal.OpenToolName, map[string]any{"command": script}, tctx)
		testutil.FailErr(t, "terminal_open", err)
		var opened struct {
			ID string `json:"id"`
		}
		testutil.FailErr(t, "decode open", json.Unmarshal([]byte(openRaw), &opened))
		defer func() {
			_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": opened.ID}, tctx)
		}()
		assertScreenSettled(t, "terminal_open", openRaw, true)

		sendRaw, err := reg.Run(t.Context(), terminal.SendToolName, map[string]any{"id": opened.ID, "input": "hi{Enter}"}, tctx)
		testutil.FailErr(t, "terminal_send", err)
		assertScreenSettled(t, "terminal_send", sendRaw, true)

		snapRaw, err := reg.Run(t.Context(), terminal.SnapshotToolName, map[string]any{"id": opened.ID, "idle_ms": 100.0, "timeout_ms": 2000.0}, tctx)
		testutil.FailErr(t, "terminal_snapshot", err)
		assertScreenSettled(t, "terminal_snapshot", snapRaw, true)

		readRaw, err := reg.Run(t.Context(), terminal.ReadToolName, map[string]any{"id": opened.ID, "idle_ms": 100.0, "timeout_ms": 2000.0}, tctx)
		testutil.FailErr(t, "terminal_read", err)
		assertReadSettled(t, "terminal_read", readRaw, true)
	})

	t.Run("slow_printing_program", func(t *testing.T) {
		script := filepath.Join(dir, "slow.sh")
		// Print slowly for ~6.5s after input so terminal_send's default 5s cap
		// captures mid-output, then finish and wait at a prompt.
		body := "#!/bin/sh\n" +
			"printf 'READY\\n'\n" +
			"IFS= read -r _\n" +
			"i=0\n" +
			"while [ \"$i\" -lt 165 ]; do\n" +
			"  printf 'tick%d ' \"$i\"\n" +
			"  sleep 0.04\n" +
			"  i=$((i + 1))\n" +
			"done\n" +
			"printf '\\nDONE\\n'\n" +
			"IFS= read -r _\n"
		testutil.FailErr(t, "write slow script", os.WriteFile(script, []byte(body), 0o700))

		openRaw, err := reg.Run(t.Context(), terminal.OpenToolName, map[string]any{"command": script}, tctx)
		testutil.FailErr(t, "terminal_open slow", err)
		var opened struct {
			ID string `json:"id"`
		}
		testutil.FailErr(t, "decode open slow", json.Unmarshal([]byte(openRaw), &opened))
		defer func() {
			_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": opened.ID}, tctx)
		}()
		assertScreenSettled(t, "terminal_open slow", openRaw, true)

		sendRaw, err := reg.Run(t.Context(), terminal.SendToolName, map[string]any{"id": opened.ID, "input": "go{Enter}"}, tctx)
		testutil.FailErr(t, "terminal_send slow", err)
		assertScreenSettled(t, "terminal_send slow mid-output", sendRaw, false)

		snapBusyRaw, err := reg.Run(t.Context(), terminal.SnapshotToolName, map[string]any{"id": opened.ID, "idle_ms": 150.0, "timeout_ms": 300.0}, tctx)
		testutil.FailErr(t, "terminal_snapshot slow mid-output", err)
		assertScreenSettled(t, "terminal_snapshot slow mid-output", snapBusyRaw, false)

		readBusyRaw, err := reg.Run(t.Context(), terminal.ReadToolName, map[string]any{"id": opened.ID, "idle_ms": 150.0, "timeout_ms": 300.0}, tctx)
		testutil.FailErr(t, "terminal_read slow mid-output", err)
		assertReadSettled(t, "terminal_read slow mid-output", readBusyRaw, false)

		snapDoneRaw, err := reg.Run(t.Context(), terminal.SnapshotToolName, map[string]any{"id": opened.ID, "idle_ms": 200.0, "timeout_ms": 5000.0}, tctx)
		testutil.FailErr(t, "terminal_snapshot slow after done", err)
		assertScreenSettled(t, "terminal_snapshot slow after done", snapDoneRaw, true)
	})
}
