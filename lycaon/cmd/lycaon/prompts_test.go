package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPromptPreviewTypedVariables(t *testing.T) {
	args := []string{
		"guidance/tool-procedures", "--var", "profile_has_command=true", "--var", "profile_command_external_exec=true",
		"--var", "profile_has_terminal_open=false", "--var", "count=3",
		"--var", `runner_capability_request_tools=["command"]`, "--var", `literal="false"`,
		"--var", "label=plain text", "--var", `row={"name":"command"}`,
		"--var", "missing=null",
	}
	flags, err := parsePromptsRenderFlags(args)
	testutil.FailErr(t, "parse preview flags", err)
	want := map[string]any{
		"profile_has_command": true, "profile_command_external_exec": true, "profile_has_terminal_open": false, "count": float64(3),
		"runner_capability_request_tools": []any{"command"}, "literal": "false", "label": "plain text",
		"row": map[string]any{"name": "command"}, "missing": nil,
	}
	if !reflect.DeepEqual(flags.vars, want) {
		t.Fatalf("typed vars = %#v, want %#v", flags.vars, want)
	}

	var stdout, stderr bytes.Buffer
	exitCode, err := executePromptsRender(t.Context(), append(append([]string(nil), args...), "--json"), &stdout, &stderr)
	testutil.FailErr(t, "render typed preview through CLI", err)
	if exitCode != 0 {
		t.Fatalf("exitCode = %d, stderr = %s", exitCode, stderr.String())
	}
	var result promptsRenderJSON
	testutil.FailErr(t, "decode typed preview JSON", json.Unmarshal(stdout.Bytes(), &result))
	if !strings.Contains(result.Output, "VERIFY_UNVERIFIABLE") {
		t.Fatalf("preview did not select the command procedures: %s", result.Output)
	}

	disabledArgs := append(append([]string(nil), args...), "--var", "profile_command_external_exec=false", "--json")
	stdout.Reset()
	stderr.Reset()
	exitCode, err = executePromptsRender(t.Context(), disabledArgs, &stdout, &stderr)
	testutil.FailErr(t, "render disabled preview through CLI", err)
	if exitCode != 0 {
		t.Fatalf("disabled exitCode = %d, stderr = %s", exitCode, stderr.String())
	}
	result = promptsRenderJSON{}
	testutil.FailErr(t, "decode disabled preview JSON", json.Unmarshal(stdout.Bytes(), &result))
	if strings.Contains(result.Output, "VERIFY_UNVERIFIABLE") {
		t.Fatalf("a false flag must leave its text out: %s", result.Output)
	}
}

func TestPromptRenderSkillFlags(t *testing.T) {
	args := []string{
		"--skill", "write-a-skill", "--resource", "references/FORMAT.md",
		"--surface", "implement_routing", "--check",
	}
	flags, err := parsePromptsRenderFlags(args)
	testutil.FailErr(t, "parse skill flags", err)
	if flags.skillName != "write-a-skill" || flags.resource != "references/FORMAT.md" ||
		flags.surfaceID != "implement_routing" || !flags.check || flags.ref != "" {
		t.Fatalf("flags = %#v", flags)
	}

	var stdout, stderr bytes.Buffer
	exitCode, err := executePromptsRender(t.Context(), append(args, "--json"), &stdout, &stderr)
	testutil.FailErr(t, "render skill resource through CLI", err)
	if exitCode != 0 {
		t.Fatalf("exitCode = %d, stderr = %s", exitCode, stderr.String())
	}
	var result promptsRenderJSON
	testutil.FailErr(t, "decode skill resource JSON", json.Unmarshal(stdout.Bytes(), &result))
	if !strings.Contains(result.Output, "SKILL.md field table") {
		t.Fatalf("resource preview did not render: %s", result.Output)
	}
}

func TestPromptRenderSkillFlagExclusivity(t *testing.T) {
	if _, err := parsePromptsRenderFlags([]string{"guidance/tool-procedures", "--skill", "write-a-skill"}); err == nil {
		t.Fatal("a template ref and --skill must be mutually exclusive")
	}
	if _, err := parsePromptsRenderFlags([]string{"--resource", "references/FORMAT.md"}); err == nil {
		t.Fatal("--resource without --skill must fail")
	}
	if _, err := parsePromptsRenderFlags([]string{"--surface", "implement_routing"}); err == nil {
		t.Fatal("--surface without --skill must fail")
	}
}

// An author's check fails with exit code 1 and names what the persona lost,
// apart from the rendered text.
func TestPromptRenderCheckReportsABrokenPersona(t *testing.T) {
	project := t.TempDir()
	agents := filepath.Join(project, settingsoverlay.DirName(), "prompt_files", "agents")
	testutil.FailErr(t, "create prompt override", os.MkdirAll(agents, 0o750))
	testutil.FailErr(t, "write prompt override", os.WriteFile(filepath.Join(agents, "implementer.md"), []byte("## Grounding\n\nStripped."), 0o600))

	var stdout, stderr bytes.Buffer
	exitCode, err := executePromptsRender(t.Context(), []string{"--project", project, "--agent", "implementer", "--check"}, &stdout, &stderr)
	testutil.FailErr(t, "check persona", err)
	if exitCode != 1 || !strings.Contains(stderr.String(), "violation: missing_heading:") {
		t.Fatalf("exit %d, stderr %q", exitCode, stderr.String())
	}
	if !strings.HasSuffix(stdout.String(), "Stripped.\n") || strings.Contains(stdout.String(), "violation:") {
		t.Fatalf("stdout = %q, want only the rendered persona", stdout.String())
	}
}

func TestPromptRenderCheckWithoutAPersonaSaysItChecksNothing(t *testing.T) {
	var stdout, stderr bytes.Buffer
	exitCode, err := executePromptsRender(t.Context(), []string{"partials/finish-handoff.md", "--check"}, &stdout, &stderr)
	testutil.FailErr(t, "check template", err)
	if exitCode != 0 || !strings.Contains(stderr.String(), "pass --agent") {
		t.Fatalf("exit %d, stderr %q", exitCode, stderr.String())
	}
}

func TestPromptRenderFailureNamesTheCause(t *testing.T) {
	for _, tc := range []struct{ arg, want string }{
		{"--no-such-flag", "--no-such-flag"},
		{"partials/no-such-template.md", "no-such-template"},
	} {
		var stdout, stderr bytes.Buffer
		_, err := executePromptsRender(t.Context(), []string{tc.arg}, &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), tc.want) || stdout.Len() != 0 {
			t.Fatalf("%s: err %v, stdout %q", tc.arg, err, stdout.String())
		}
	}
}
