package native

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTerminalSnapshotAltScreenGrid(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	bg := newTestBackgroundRegistry(t)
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
			bg := newTestBackgroundRegistry(t)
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
			var result struct {
				ID    string `json:"id"`
				State struct {
					Running  bool `json:"running"`
					ExitCode *int `json:"exit_code"`
				} `json:"state"`
			}
			check := func(raw string) {
				t.Helper()
				testutil.FailErr(t, "decode terminal state", json.Unmarshal([]byte(raw), &result))
				if result.State.Running != tc.running || (tc.running && result.State.ExitCode != nil) || (!tc.running && (result.State.ExitCode == nil || *result.State.ExitCode != tc.code)) {
					t.Fatalf("terminal state = %+v, want running=%v exit=%d", result.State, tc.running, tc.code)
				}
			}
			// Decode the handle before assertions so even a failing test closes its process.
			testutil.FailErr(t, "decode terminal handle", json.Unmarshal([]byte(raw), &result))
			defer func() {
				_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": result.ID}, tctx)
			}()
			check(raw)
			raw, err = reg.Run(t.Context(), terminal.SnapshotToolName, map[string]any{"id": result.ID}, tctx)
			testutil.FailErr(t, "snapshot status terminal", err)
			check(raw)
			if tc.running {
				raw, err = reg.Run(t.Context(), terminal.SendToolName, map[string]any{"id": result.ID, "input": "done{Enter}"}, tctx)
				testutil.FailErr(t, "finish interactive terminal", err)
				tc.running, tc.code = false, 7
				check(raw)
			}
		})
	}
}

type termTestOutcomeStore struct {
	mu      sync.Mutex
	records map[string]scratchexport.ExportOutcome
}

func (s *termTestOutcomeStore) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[sessionID+"\x00"+invocationID] = outcome
	return nil
}

func (s *termTestOutcomeStore) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[sessionID+"\x00"+invocationID]
	return rec, ok, nil
}

func TestTerminalSnapshotSaveAsRealCapturePreservesVisualCustodyReplayAndLateFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	bg := newTestBackgroundRegistry(t)
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register", RegisterTerminalSessionTools(reg, bg))

	dir := t.TempDir()
	script := filepath.Join(dir, "tui.sh")
	body := "#!/bin/sh\n" +
		"printf '\\033[?1049h\\033[H\\033[2J'\n" +
		"printf 'TERM-SAVEAS-HEADER\\n'\n" +
		"IFS= read -r _\n"
	testutil.FailErr(t, "write script", os.WriteFile(script, []byte(body), 0o755))

	scratchDir := t.TempDir()
	hostMetaDir := t.TempDir()
	outcomes := &termTestOutcomeStore{records: make(map[string]scratchexport.ExportOutcome)}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	openCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-term-saveas", ProjectID: "proj"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	openRaw, err := reg.Run(context.Background(), terminal.OpenToolName, map[string]any{
		"command": script,
		"winsize": map[string]any{"cols": 80.0, "rows": 24.0},
	}, openCtx)
	testutil.FailErr(t, "terminal_open", err)
	var opened terminal.OpenResult
	testutil.FailErr(t, "unmarshal open", json.Unmarshal([]byte(openRaw), &opened))
	handle := opened.ID
	defer func() {
		_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": handle}, openCtx)
	}()

	makeSnapCtx := func(invID string, maxSpill int) (tools.ToolContext, *tools.ToolInvocationOut) {
		out := &tools.ToolInvocationOut{}
		return tools.ToolContext{
			Invocation: tools.Invocation{ID: invID},
			Identity:   tools.InvocationIdentity{SessionID: "sess-term-saveas", ProjectID: "proj", MessageID: "m1", ToolCallID: invID},
			Source:     openCtx.Source,
			Host: tools.InvocationHost{
				SessionScratchDir:           scratchDir,
				SessionScratchExportMetaDir: hostMetaDir,
				ScratchExport:               svc,
				MaxToolSpillBytes:           maxSpill,
				AuthorizeScratchWrite:       func(context.Context, scratch.Destination) error { return nil },
			},
			Effects: tools.InvocationEffects{Out: out},
		}, out
	}

	// 1. Real authorized terminal_snapshot export preserves visual PNG attachment,
	// retains native surface/state/snapshot/receipt in saved JSON, and binds
	// conservative CustodyMixed + ExternalUntrusted + ExactMappingValid=false.
	snapCtx, snapOut := makeSnapCtx("inv-term-save-1", 64<<20)
	rawOut, err := reg.Run(context.Background(), terminal.SnapshotToolName, map[string]any{
		"id":         handle,
		"idle_ms":    150.0,
		"timeout_ms": 2000.0,
		"caption":    "TUI export",
		"save_as":    "term-snap.json",
	}, snapCtx)
	testutil.FailErr(t, "terminal_snapshot save_as", err)
	if snapOut.Visual == nil || snapOut.Visual.Source != api.VisualArtifactSourceCapture || len(snapOut.Visual.Bytes) == 0 {
		t.Fatalf("terminal_snapshot save_as lost visual attachment: %+v", snapOut.Visual)
	}
	var env struct {
		ID      string                     `json:"id"`
		Observe string                     `json:"observe"`
		Saved   scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal term saved envelope", json.Unmarshal([]byte(rawOut), &env))
	if env.ID != handle || env.Saved.Path != "@scratch/term-snap.json" || !env.Saved.Complete {
		t.Fatalf("unexpected terminal_snapshot saved envelope: %+v", env)
	}
	savedRaw, err := os.ReadFile(filepath.Join(scratchDir, "term-snap.json"))
	testutil.FailErr(t, "read term-snap.json", err)
	var savedSnap terminal.SnapshotResult
	testutil.FailErr(t, "decode saved SnapshotResult", json.Unmarshal(savedRaw, &savedSnap))
	if savedSnap.Surface != "tui" || !savedSnap.State.AltScreen || !strings.HasPrefix(strings.TrimRight(savedSnap.Snapshot.Lines[0], " "), "TERM-SAVEAS-HEADER") {
		t.Fatalf("saved term-snap.json missing native state/grid: %+v", savedSnap)
	}
	assess, err := svc.Inspect(hostMetaDir, scratchDir, "sess-term-saveas", "term-snap.json", true)
	testutil.FailErr(t, "inspect term-snap.json custody", err)
	if !assess.Found || assess.Custody != scratchexport.CustodyMixed || !assess.ExternalUntrusted || assess.ExactMappingValid {
		t.Fatalf("term-snap.json must bind conservative CustodyMixed + ExternalUntrusted + ExactMappingValid=false: %+v", assess)
	}

	// 2. Same-occurrence replay after removing saved file does NOT recapture or recreate!
	testutil.FailErr(t, "remove term-snap.json", os.Remove(filepath.Join(scratchDir, "term-snap.json")))
	replayed, err := reg.Run(context.Background(), terminal.SnapshotToolName, map[string]any{
		"id":      handle,
		"save_as": "term-snap.json",
	}, snapCtx)
	testutil.FailErr(t, "terminal_snapshot replay", err)
	if replayed != rawOut {
		t.Fatalf("replayed terminal_snapshot differed:\ngot:  %s\nwant: %s", replayed, rawOut)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "term-snap.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("replay recreated removed term-snap.json: %v", statErr)
	}

	// 3. Late publication failure (tiny ceiling) preserves original snapshot
	// result with export_error attached AND keeps visual attachment intact!
	lateCtx, lateOut := makeSnapCtx("inv-term-late", 16)
	lateRaw, err := reg.Run(context.Background(), terminal.SnapshotToolName, map[string]any{
		"id":         handle,
		"idle_ms":    100.0,
		"timeout_ms": 2000.0,
		"save_as":    "term-late.json",
	}, lateCtx)
	testutil.FailErr(t, "terminal_snapshot late failure must preserve original result", err)
	if !strings.Contains(lateRaw, "TERM-SAVEAS-HEADER") || !strings.Contains(lateRaw, `"export_error"`) {
		t.Fatalf("late publication failure lost original terminal snapshot or export_error: %s", lateRaw)
	}
	if lateOut.Visual == nil || len(lateOut.Visual.Bytes) == 0 {
		t.Fatalf("late publication failure lost visual attachment")
	}
}
