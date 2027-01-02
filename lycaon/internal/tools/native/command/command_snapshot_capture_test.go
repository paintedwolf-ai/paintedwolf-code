package command_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// Minimal valid 1x1 PNG bytes.
var testPNGBytes, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")

// snapshotFixture runs snapshot calls through the program entry in a project
// that holds sample.png.
type snapshotFixture struct {
	*programtest.Fixture
	out *tools.ToolInvocationOut
}

func newSnapshotFixture(t *testing.T) *snapshotFixture {
	t.Helper()
	f := &snapshotFixture{out: &tools.ToolInvocationOut{}}
	f.Fixture = programtest.New(t, programtest.Options{Context: func(_ string, tc *tools.ToolContext) { tc.Effects.Out = f.out }})
	testutil.FailErr(t, "write picture", os.WriteFile(filepath.Join(f.Dir, "sample.png"), testPNGBytes, 0o644))
	return f
}

func (f *snapshotFixture) capture(t *testing.T, source string, config map[string]any) (string, error) {
	t.Helper()
	tool := &command.CommandTool{Runner: hostcmd.NewRunner(), Programs: f.Runtime, Boundary: f.Boundary, Background: f.Background}
	return f.Invoke(t, t.Context(), "command", map[string]any{"command": source, "snapshot_capture": config, "wait_ms": 5000.0}, tool.Run)
}

func TestSnapshotCaptureRefusesWhatItCannotServe(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		config       map[string]any
		want         policycode.Code
	}{
		{"protected variable", "", map[string]any{"env_var": "GIT_EXEC_PATH"}, policycode.EnvKeyInvalid},
		{"scale variable", "snapshot_capture_reserved_env_var", map[string]any{"env_var": "APP_SNAPSHOT_SCALE"}, policycode.ToolArgsInvalid},
		{"view variable", "snapshot_capture_reserved_env_var", map[string]any{"env_var": "APP_SNAPSHOT_VIEW"}, policycode.ToolArgsInvalid},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newSnapshotFixture(t)
			_, err := f.capture(t, "printf x > started", c.config)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != c.want || (c.reason != "" && reject.Data["reason"] != c.reason) {
				t.Fatalf("got %v, want %s %s", err, c.want, c.reason)
			}
			if _, err := os.Stat(filepath.Join(f.Dir, "started")); !os.IsNotExist(err) {
				t.Fatalf("the refused call ran its command: %v", err)
			}
		})
	}
}

func TestACallMakesOneCapture(t *testing.T) {
	cmd, _ := newCommandTool(t)
	_, err := cmd.Run(t.Context(), map[string]any{"command": "echo hello", "snapshot_capture": map[string]any{}, "terminal_capture": map[string]any{}}, commandToolContext(t.TempDir(), "sess-1", "worker-1"))
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ToolArgsInvalid {
		t.Fatalf("got %v, want %s", err, policycode.ToolArgsInvalid)
	}
}

func TestSnapshotCaptureWithoutAPictureNamesItsVariable(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load snapshot feedback", err)
	formatter := guidance.NewStaticRejectFormatter(hints)
	for _, envVar := range []string{"APP_SNAPSHOT", "PW_CAPTURE_FILE"} {
		t.Run(envVar, func(t *testing.T) {
			f := newSnapshotFixture(t)
			_, err := f.capture(t, "echo normal-output", map[string]any{"env_var": envVar})
			rejected := toolrejection.AsToolReject(err)
			if rejected == nil || rejected.Code != policycode.SnapshotFileNotProduced || rejected.Data["env_var"] != envVar {
				t.Fatalf("snapshot refusal lost its configured input: %v", err)
			}
			text, err := formatter.Format(t.Context(), rejected.Code.String(), rejected.Data)
			testutil.FailErr(t, "render snapshot observation", err)
			if !strings.Contains(text, envVar) || (envVar != "APP_SNAPSHOT" && strings.Contains(text, "APP_SNAPSHOT")) {
				t.Fatalf("snapshot feedback names another variable: %s", text)
			}
		})
	}
}

// A snapshot command is read like any other: variables, folders, several
// statements, and programs that inherit the environment.
func TestSnapshotCaptureRunsLikeAnyCommand(t *testing.T) {
	for _, c := range []struct {
		name, source string
		config       map[string]any
	}{
		{"the program reads the variable", "/bin/sh draw.sh", map[string]any{}},
		{"the command passes the variable on", `/bin/cp sample.png "$APP_SNAPSHOT"`, map[string]any{}},
		{"a script in a named folder", `/bin/cp draw.sh "$scratch/x.sh" && /bin/sh "$scratch/x.sh"`, map[string]any{}},
		{"another variable and a view", `test "$APP_SNAPSHOT_VIEW" = settings && /bin/cp sample.png "$SHOT"`, map[string]any{"env_var": "SHOT", "view": "settings"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newSnapshotFixture(t)
			testutil.FailErr(t, "write script", os.WriteFile(filepath.Join(f.Dir, "draw.sh"), []byte("cp sample.png \"$APP_SNAPSHOT\"\n"), 0o644))
			c.config["caption"] = "Chess board preview"
			raw, err := f.capture(t, c.source, c.config)
			testutil.FailErr(t, "capture", err)
			var result struct {
				command.ProgramOutcome
				Snapshot *command.SnapshotCaptureResult `json:"snapshot_capture"`
			}
			testutil.FailErr(t, "decode "+raw, json.Unmarshal([]byte(raw), &result))
			if shot := result.Snapshot; result.Status != 0 || shot == nil || shot.Surface != "gui" || shot.Format != "png" || shot.Width != 1 || shot.Height != 1 {
				t.Fatalf("result = %s", raw)
			}
			picture := f.out.Visual
			if picture == nil || !picture.Perceive || picture.Source != api.VisualArtifactSourceCapture || picture.Caption != "Chess board preview" || picture.Width != 1 || picture.Height != 1 {
				t.Fatalf("attached picture = %+v", picture)
			}
		})
	}
}

func TestSnapshotCaptureOfAFailedCommandAttachesNothing(t *testing.T) {
	f := newSnapshotFixture(t)
	raw, err := f.capture(t, `/bin/cp sample.png "$APP_SNAPSHOT"; exit 3`, map[string]any{})
	testutil.FailErr(t, "capture", err)
	var result command.ProgramOutcome
	testutil.FailErr(t, "decode "+raw, json.Unmarshal([]byte(raw), &result))
	if result.Status != 3 || f.out.Visual != nil {
		t.Fatalf("result = %s, picture = %+v", raw, f.out.Visual)
	}
	details := f.out.Facts.FeedbackFor(policycode.SnapshotNotCaptured).Details
	if details["snapshot_not_captured"] != true || details["snapshot_interrupted"] != false || details["env_var"] != "APP_SNAPSHOT" {
		t.Fatalf("nonzero snapshot capture facts = %+v, want snapshot_not_captured=true snapshot_interrupted=false", details)
	}
}

// A snapshot program that does not exit is told as running, with what it has
// left at the path it was given, and no snapshot.
func TestCommandSnapshotCaptureOfAProgramThatRunsOn(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		written      bool
	}{
		{"writes nothing", "/bin/sleep 600", false},
		{"stays open after writing", `/bin/cp sample.png "$APP_SNAPSHOT"; /bin/sleep 600`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSnapshotFixture(t)
			out, err := f.capture(t, tc.source, map[string]any{})
			testutil.FailErr(t, "capture a program that runs on", err)
			var running struct {
				Handle string `json:"handle"`
			}
			testutil.FailErr(t, "decode running result", json.Unmarshal([]byte(out), &running))
			if running.Handle != "" {
				_, err = f.Background.Lifecycle.Stop(f.Session, running.Handle, bgprocess.TerminationStoppedByAgent)
				testutil.FailErr(t, "stop the program", err)
			}
			details := f.out.Facts.FeedbackFor(policycode.SnapshotProgramRunning).Details
			handles, _ := details["live_command_handles"].([]string)
			if details["snapshot_written"] != tc.written || details["env_var"] != "APP_SNAPSHOT" ||
				len(handles) != 1 || handles[0] != running.Handle || f.out.Visual != nil {
				t.Fatalf("running capture %s, facts %+v", out, details)
			}
		})
	}
}

// A snapshot_capture call never parks even when until_complete is true: at the
// time limit it returns as running with its handle and what is there so far.
// Shown across three unrelated kinds of programs that do not exit by themselves:
// a long-running/window process, a server, and a prompt waiting for input.
func TestSnapshotCaptureNeverParksWithUntilComplete(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
	}{
		{"window or long-running process", `/bin/sh -c 'printf "window open\n"; exec /bin/sleep 600'`},
		{"server staying open", `/bin/sh -c 'printf "listening on port\n"; while true; do /bin/sleep 60; done'`},
		{"prompt waiting for input", `/bin/sh -c 'printf "Enter token: "; /bin/sleep 600 | read _'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSnapshotFixture(t)
			f.Runtime.InlineWait = 150 * time.Millisecond
			tool := &command.CommandTool{Runner: hostcmd.NewRunner(), Programs: f.Runtime, Boundary: f.Boundary, Background: f.Background}
			out, err := f.Invoke(t, t.Context(), "command", map[string]any{
				"command":          tc.source,
				"snapshot_capture": map[string]any{},
				"until_complete":   true,
			}, tool.Run)
			testutil.FailErr(t, "snapshot_capture with until_complete", err)
			var running struct {
				State  api.CommandProgramState `json:"state"`
				Handle string                  `json:"handle"`
			}
			testutil.FailErr(t, "decode running result: "+out, json.Unmarshal([]byte(out), &running))
			if running.Handle != "" {
				_, stopErr := f.Background.Lifecycle.Stop(f.Session, running.Handle, bgprocess.TerminationStoppedByAgent)
				testutil.FailErr(t, "stop running process", stopErr)
			}
			if running.State != api.CommandProgramStateRunning || running.Handle == "" {
				t.Fatalf("got state=%q handle=%q (raw=%s), want running with handle (must not park)", running.State, running.Handle, out)
			}
			details := f.out.Facts.FeedbackFor(policycode.SnapshotProgramRunning).Details
			if details["snapshot_program_running"] != true || details["env_var"] != "APP_SNAPSHOT" || f.out.Visual != nil {
				t.Fatalf("running capture facts = %+v, visual = %+v", details, f.out.Visual)
			}
		})
	}
}

func TestSnapshotCaptureInterruptedSaysMissing(t *testing.T) {
	f := newSnapshotFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	tool := &command.CommandTool{Runner: hostcmd.NewRunner(), Programs: f.Runtime, Boundary: f.Boundary, Background: f.Background}
	out, err := f.Invoke(t, ctx, "command", map[string]any{
		"command":          "/bin/sleep 600",
		"snapshot_capture": map[string]any{},
		"until_complete":   true,
	}, tool.Run)
	if err != nil {
		// Context cancellation may surface as an error before receipt encoding.
		return
	}
	var ended struct {
		State  api.CommandProgramState `json:"state"`
		Handle string                  `json:"handle"`
	}
	testutil.FailErr(t, "decode interrupted result: "+out, json.Unmarshal([]byte(out), &ended))
	if ended.Handle != "" {
		_, _ = f.Background.Lifecycle.Stop(f.Session, ended.Handle, bgprocess.TerminationStoppedByAgent)
		return
	}
	details := f.out.Facts.FeedbackFor(policycode.SnapshotNotCaptured).Details
	if details["snapshot_not_captured"] != true || details["snapshot_interrupted"] != true {
		t.Fatalf("interrupted snapshot facts = %+v, want snapshot_not_captured=true snapshot_interrupted=true (raw=%s)", details, out)
	}
}

func TestTerminalCaptureNeverParksWithUntilComplete(t *testing.T) {
	f := newSnapshotFixture(t)
	tool := &command.CommandTool{Runner: hostcmd.NewRunner(), Programs: f.Runtime, Boundary: f.Boundary, Background: f.Background}
	out, err := f.Invoke(t, t.Context(), "command", map[string]any{
		"command":          "/bin/echo ok",
		"terminal_capture": map[string]any{"winsize": map[string]any{"cols": 80, "rows": 24}},
		"until_complete":   true,
	}, tool.Run)
	testutil.FailErr(t, "terminal_capture with until_complete", err)
	if !strings.Contains(out, `"terminal_capture"`) {
		t.Fatalf("terminal_capture result missing capture: %s", out)
	}
}
