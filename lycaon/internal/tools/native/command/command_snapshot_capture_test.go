package command_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Minimal valid 1x1 PNG bytes.
var testPNGBytes, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")

func TestCommandSnapshotCaptureIncompatibleArgs(t *testing.T) {
	cmd, _ := newCommandTool(t)
	root := t.TempDir()
	tctx := commandToolContext(root, "sess-1", "worker-1")

	for _, field := range []string{"terminal_capture", "pipeline", "stdin", "background"} {
		args := map[string]any{
			"command":          "echo hello",
			"snapshot_capture": map[string]any{},
		}
		switch field {
		case "pipeline":
			delete(args, "command")
			args["pipeline"] = []any{"echo hello"}
		case "background":
			args[field] = true
		case "terminal_capture":
			args[field] = map[string]any{}
		default:
			args[field] = "some input"
		}

		_, err := cmd.Run(context.Background(), args, tctx)
		tr := toolrejection.AsToolReject(err)
		if tr == nil || tr.Code != policycode.ToolArgsInvalid {
			t.Fatalf("field %s: expected TOOL_ARGS_INVALID reject, got %v", field, err)
		}
	}
}

func TestCommandSnapshotCaptureMissingFileRejection(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load snapshot feedback", err)
	formatter := guidance.NewStaticRejectFormatter(hints)
	for _, envVar := range []string{"APP_SNAPSHOT", "PW_CAPTURE_FILE"} {
		t.Run(envVar, func(t *testing.T) {
			cmd, _ := newCommandTool(t)
			tctx := commandToolContext(t.TempDir(), "sess-1", "worker-1")
			_, err := cmd.Run(t.Context(), map[string]any{
				"command":          "echo normal-output",
				"snapshot_capture": map[string]any{"env_var": envVar},
			}, tctx)
			rejected := toolrejection.AsToolReject(err)
			if rejected == nil || rejected.Code != policycode.SnapshotFileNotProduced || rejected.Data["env_var"] != envVar {
				t.Fatalf("snapshot refusal lost its configured input: %v", err)
			}
			text, err := formatter.Format(rejected.Code.String(), rejected.Data)
			testutil.FailErr(t, "render snapshot observation", err)
			if !strings.Contains(text, envVar) || strings.Contains(text, "Fix:") || strings.Contains(text, "Next:") || (envVar != "APP_SNAPSHOT" && strings.Contains(text, "APP_SNAPSHOT")) {
				t.Fatalf("snapshot feedback guessed a contract or repair: %s", text)
			}
		})
	}
}

func TestCommandSnapshotCaptureSuccess(t *testing.T) {
	cmd, _ := newCommandTool(t)
	root := t.TempDir()
	tctx := commandToolContext(root, "sess-1", "worker-1")
	tctx.Effects.Out = &tools.ToolInvocationOut{}

	helperScript := filepath.Join(root, "snapshot_app.sh")
	pngFile := filepath.Join(root, "sample.png")
	if err := os.WriteFile(pngFile, testPNGBytes, 0644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	scriptContent := "#!/bin/sh\ncp \"" + pngFile + "\" \"$APP_SNAPSHOT\"\nexit 0\n"
	if err := os.WriteFile(helperScript, []byte(scriptContent), 0755); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	args := map[string]any{
		"command": "/bin/sh " + helperScript,
		"snapshot_capture": map[string]any{
			"caption": "Chess board preview",
			"scale":   2.0,
		},
	}

	outStr, err := cmd.Run(context.Background(), args, tctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if tctx.Effects.Out.Visual == nil {
		t.Fatal("expected tctx.Effects.Out.Visual to be populated")
	}
	if !tctx.Effects.Out.Visual.Perceive {
		t.Fatal("expected Visual.Perceive to be true")
	}
	if tctx.Effects.Out.Visual.Source != api.VisualArtifactSourceCapture {
		t.Fatalf("expected source %q, got %q", api.VisualArtifactSourceCapture, tctx.Effects.Out.Visual.Source)
	}
	if tctx.Effects.Out.Visual.Caption != "Chess board preview" {
		t.Fatalf("caption = %q", tctx.Effects.Out.Visual.Caption)
	}
	if tctx.Effects.Out.Visual.Width != 1 || tctx.Effects.Out.Visual.Height != 1 {
		t.Fatalf("dimensions = %dx%d, want 1x1", tctx.Effects.Out.Visual.Width, tctx.Effects.Out.Visual.Height)
	}

	var parsed struct {
		ExitCode        int `json:"exit_code"`
		SnapshotCapture struct {
			Surface   string `json:"surface"`
			Format    string `json:"format"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
			SizeBytes int64  `json:"size_bytes"`
			Caption   string `json:"caption"`
		} `json:"snapshot_capture"`
	}
	if err := json.Unmarshal([]byte(outStr), &parsed); err != nil {
		t.Fatalf("failed to parse output json: %v, raw: %s", err, outStr)
	}

	if parsed.ExitCode != 0 {
		t.Fatalf("exit code = %d, want 0", parsed.ExitCode)
	}
	if parsed.SnapshotCapture.Surface != "gui" {
		t.Fatalf("surface = %q, want gui", parsed.SnapshotCapture.Surface)
	}
	if !strings.EqualFold(parsed.SnapshotCapture.Format, "png") {
		t.Fatalf("format = %q, want png", parsed.SnapshotCapture.Format)
	}
	if parsed.SnapshotCapture.Width != 1 || parsed.SnapshotCapture.Height != 1 {
		t.Fatalf("dimensions in json = %dx%d, want 1x1", parsed.SnapshotCapture.Width, parsed.SnapshotCapture.Height)
	}
}

func TestCommandSnapshotCaptureUnderControlPlaneSessionScratch(t *testing.T) {
	cmd, _ := newCommandTool(t)
	root := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", stateDir)
	scratchDir := filepath.Join(stateDir, "scratch", "sess-1")
	testutil.FailErr(t, "create session scratch", os.MkdirAll(scratchDir, 0755))

	tctx := commandToolContext(root, "sess-1", "worker-1")
	tctx.Host.SessionScratchDir = scratchDir
	tctx.Effects.Out = &tools.ToolInvocationOut{}

	helperScript := filepath.Join(root, "snapshot_app.sh")
	pngFile := filepath.Join(root, "sample.png")
	testutil.FailErr(t, "write png", os.WriteFile(pngFile, testPNGBytes, 0644))
	scriptContent := "#!/bin/sh\ncp \"" + pngFile + "\" \"$APP_SNAPSHOT\"\nexit 0\n"
	testutil.FailErr(t, "write script", os.WriteFile(helperScript, []byte(scriptContent), 0755))

	_, err := cmd.Run(t.Context(), map[string]any{
		"command":          "/bin/sh " + helperScript,
		"snapshot_capture": map[string]any{"caption": "Control-plane scratch capture"},
	}, tctx)
	testutil.FailErr(t, "run snapshot capture in session scratch", err)
	if tctx.Effects.Out.Visual == nil {
		t.Fatal("expected captured visual artifact")
	}
}

func TestRunningSnapshotCommandStatesWhetherItsImageExists(t *testing.T) {
	for _, tc := range []struct {
		name      string
		script    string
		wait      float64
		wantState string
	}{
		{"missing", "", 50, "missing"},
		{"empty", ": > \"$APP_SNAPSHOT\"\nexec sleep 30\n", 3000, "empty"},
		{"present", "printf image > \"$APP_SNAPSHOT\"\nexec sleep 30\n", 3000, "present"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, reg := newCommandTool(t)
			root := t.TempDir()
			tctx := commandToolContext(root, "sess-1", "")
			tctx.Effects.Out = &tools.ToolInvocationOut{}
			t.Cleanup(func() {
				_ = reg.Lifecycle.DisposeSession(context.Background(), "sess-1", bgprocess.TerminationChatDeleted)
			})
			line := "sleep 30"
			if tc.script != "" {
				script := filepath.Join(root, "snapshot_app.sh")
				testutil.FailErr(t, "write app", os.WriteFile(script, []byte(tc.script), 0o600))
				line = "/bin/sh " + script
			}
			_, err := cmd.Run(t.Context(), map[string]any{
				"command": line, "wait_ms": tc.wait, "snapshot_capture": map[string]any{},
			}, tctx)
			testutil.FailErr(t, "run snapshot command", err)
			if !tctx.Effects.Out.Facts.HasCode(policycode.SnapshotPending) {
				t.Fatalf("a running snapshot command reported nothing about its image: %+v", tctx.Effects.Out.Facts.Codes)
			}
			details := tctx.Effects.Out.Facts.FeedbackFor(policycode.SnapshotPending).Details
			wantPresent := tc.wantState == "present"
			wantEmpty := tc.wantState == "empty"
			wantMissing := tc.wantState == "missing"
			if details["snapshot_env_var"] != "APP_SNAPSHOT" ||
				details["snapshot_file_present"] != wantPresent ||
				details["snapshot_file_empty"] != wantEmpty ||
				details["snapshot_file_missing"] != wantMissing {
				t.Fatalf("snapshot state = %+v, want present=%v empty=%v missing=%v",
					details, wantPresent, wantEmpty, wantMissing)
			}
		})
	}
}

func TestCommandSnapshotCaptureEnvVarReservation(t *testing.T) {
	for _, reserved := range []string{"APP_SNAPSHOT_SCALE", "APP_SNAPSHOT_VIEW"} {
		t.Run("refuses_"+reserved, func(t *testing.T) {
			cmd, _ := newCommandTool(t)
			root := t.TempDir()
			tctx := commandToolContext(root, "sess-1", "worker-1")
			marker := filepath.Join(root, "started")

			_, err := cmd.Run(t.Context(), map[string]any{
				"command":          "touch " + marker,
				"snapshot_capture": map[string]any{"env_var": reserved},
			}, tctx)
			tr := toolrejection.AsToolReject(err)
			if tr == nil || tr.Code != policycode.ToolArgsInvalid {
				t.Fatalf("env_var %s: expected TOOL_ARGS_INVALID, got %v", reserved, err)
			}
			if tr.Data["reason"] != "snapshot_capture_reserved_env_var" {
				t.Fatalf("env_var %s: reason = %v, want snapshot_capture_reserved_env_var", reserved, tr.Data["reason"])
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("command started despite reserved env_var %s (stat err: %v)", reserved, statErr)
			}
		})
	}

	t.Run("custom_env_var_receives_snapshot_path", func(t *testing.T) {
		cmd, _ := newCommandTool(t)
		root := t.TempDir()
		tctx := commandToolContext(root, "sess-1", "worker-1")
		tctx.Effects.Out = &tools.ToolInvocationOut{}

		pngFile := filepath.Join(root, "sample.png")
		testutil.FailErr(t, "write png", os.WriteFile(pngFile, testPNGBytes, 0o644))
		seenPathFile := filepath.Join(root, "seen-path.txt")
		script := filepath.Join(root, "custom_snapshot.sh")
		scriptBody := "#!/bin/sh\nprintf '%s' \"$CUSTOM_SNAPSHOT_OUT\" > \"" + seenPathFile + "\"\ncp \"" + pngFile + "\" \"$CUSTOM_SNAPSHOT_OUT\"\nexit 0\n"
		testutil.FailErr(t, "write script", os.WriteFile(script, []byte(scriptBody), 0o755))

		_, err := cmd.Run(t.Context(), map[string]any{
			"command": "/bin/sh " + script,
			"snapshot_capture": map[string]any{
				"env_var": "CUSTOM_SNAPSHOT_OUT",
				"scale":   2.0,
				"view":    "settings",
			},
		}, tctx)
		testutil.FailErr(t, "run snapshot capture with custom env_var", err)
		if tctx.Effects.Out.Visual == nil {
			t.Fatal("expected captured visual artifact for custom env_var")
		}
		gotPath, readErr := os.ReadFile(seenPathFile)
		testutil.FailErr(t, "read seen snapshot path", readErr)
		if !strings.HasSuffix(string(gotPath), ".png") {
			t.Fatalf("custom env_var value = %q, want snapshot .png path", string(gotPath))
		}
	})
}
