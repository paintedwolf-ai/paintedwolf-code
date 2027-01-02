package logscli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/logview"
	"github.com/lycaon/lycaon/internal/testutil"
)

// $EDITOR names a program with optional arguments, or the literal path of an
// executable, which may contain spaces.
func TestEditConfigRunsConfiguredEditor(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, cfgDir)
	wantPath := filepath.Join(cfgDir, "logview.yaml")

	binDir := filepath.Join(t.TempDir(), "my tools")
	testutil.FailErr(t, "create editor folder", os.Mkdir(binDir, 0o755))
	argLog := filepath.Join(cfgDir, "editor-args.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argLog + "'\n"
	editorPath := filepath.Join(binDir, "record-editor.sh")
	testutil.FailErr(t, "write editor fixture", os.WriteFile(editorPath, []byte(script), 0o700))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct {
		editor string
		want   []string
	}{
		{editor: editorPath, want: []string{wantPath}},
		{editor: "record-editor.sh --wait", want: []string{"--wait", wantPath}},
		{editor: `"` + editorPath + `" --wait --name 'two words'`, want: []string{"--wait", "--name", "two words", wantPath}},
	} {
		t.Setenv("EDITOR", tc.editor)
		if err := editConfig(logview.DefaultConfig()); err != nil {
			t.Fatalf("editConfig with EDITOR=%s: %v", tc.editor, err)
		}
		raw, err := os.ReadFile(argLog)
		testutil.FailErr(t, "read recorded editor arguments", err)
		if got := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n"); !slices.Equal(got, tc.want) {
			t.Fatalf("EDITOR=%s received %q, want %q", tc.editor, got, tc.want)
		}
		testutil.FailErr(t, "clear recorded arguments", os.Remove(argLog))
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("stat saved logview.yaml: %v", err)
	}

	for _, refused := range []string{`"record-editor.sh`, "MODE=1 record-editor.sh", "record-editor.sh; record-editor.sh"} {
		t.Setenv("EDITOR", refused)
		if err := editConfig(logview.DefaultConfig()); err == nil {
			t.Fatalf("EDITOR=%s was accepted", refused)
		}
		if _, err := os.Stat(argLog); !os.IsNotExist(err) {
			t.Fatalf("EDITOR=%s ran an editor (stat: %v)", refused, err)
		}
	}
}

// runCLI runs the command as main does and returns what it printed.
func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	stdout, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	testutil.FailErr(t, "create stdout file", err)
	defer func() { _ = stdout.Close() }()
	original := os.Stdout
	os.Stdout = stdout
	defer func() { os.Stdout = original }()
	runErr := Run("pw-logs", args)
	printed, err := os.ReadFile(stdout.Name())
	testutil.FailErr(t, "read stdout file", err)
	return string(printed), runErr
}

func TestConfigCommandReadsAndSavesSettings(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, cfgDir)

	for _, step := range []struct {
		args []string
		want string
	}{
		{args: []string{"config", "path"}, want: filepath.Join(cfgDir, "logview.yaml") + "\n"},
		{args: []string{"config", "get", "head_lines"}, want: "0\n"},
		{args: []string{"config", "set", "head_lines", "12"}, want: "set head_lines = 12\n"},
		{args: []string{"config", "get", "head_lines"}, want: "12\n"},
		{args: []string{"config", "get", "color"}, want: "auto\n"},
	} {
		got, err := runCLI(t, step.args...)
		testutil.FailErr(t, strings.Join(step.args, " "), err)
		if got != step.want {
			t.Fatalf("%v printed %q, want %q", step.args, got, step.want)
		}
	}

	for _, args := range [][]string{
		{"config", "set", "color", "purple"},
		{"config", "set", "missing", "1"},
		{"config", "set", "color"},
		{"config", "get", "missing"},
		{"config", "get"},
		{"config", "remove", "color"},
	} {
		if _, err := runCLI(t, args...); err == nil {
			t.Fatalf("%v was accepted", args)
		}
	}
	saved, err := logview.LoadConfig()
	testutil.FailErr(t, "load saved settings", err)
	want := logview.DefaultConfig()
	want.HeadLines = 12
	if saved != want {
		t.Fatalf("saved settings = %+v, want %+v", saved, want)
	}
}

func TestDumpCommandPassesItsFlagsToThePrompt(t *testing.T) {
	isolateLogsEnv(t)
	registry := anchor.DefaultRegistry()
	t.Cleanup(func() { anchor.SetDefaultRegistry(registry) })

	for _, tc := range []struct {
		args []string
		want []string
	}{
		{args: []string{"dump"}, want: []string{
			"- surface_id: `implement_investigate`", "- execution_mode_previous: ``", "- fixture: `implement_investigate_idle`", "- verify_required: `false`",
		}},
		{args: []string{
			"dump", "--fixture", "implement_synthesis_first_user", "--session", "dump-1", "--previous-family", "implement_investigate", "--verify",
		}, want: []string{
			"- surface_id: `implement_synthesis`", "- execution_mode_previous: `implement_investigate`", "- session_id: `dump-1`",
			"- fixture: `implement_synthesis_first_user`", "- verify_required: `true`",
		}},
	} {
		var out bytes.Buffer
		testutil.FailErr(t, strings.Join(tc.args, " "), runWithFollowHooks(&out, followHooks{}, "pw-logs", tc.args))
		lines := strings.Split(out.String(), "\n")
		for _, want := range tc.want {
			if !slices.Contains(lines, want) {
				t.Fatalf("%v misses %q:\n%s", tc.args, want, out.String())
			}
		}
	}
}
