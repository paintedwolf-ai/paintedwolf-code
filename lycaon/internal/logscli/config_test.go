package logscli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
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
