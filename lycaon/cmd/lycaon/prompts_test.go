package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPromptPreviewTypedVariables(t *testing.T) {
	args := []string{
		"guidance/tool-procedures", "--var", "profile_has_verify=true",
		"--var", "profile_has_command=false", "--var", "count=3",
		"--var", `offered_tools=["verify"]`, "--var", `literal="false"`,
		"--var", "label=plain text", "--var", `row={"name":"verify"}`,
		"--var", "missing=null",
	}
	flags, err := parsePromptsRenderFlags(args)
	testutil.FailErr(t, "parse preview flags", err)
	want := map[string]any{
		"profile_has_verify": true, "profile_has_command": false, "count": float64(3),
		"offered_tools": []any{"verify"}, "literal": "false", "label": "plain text",
		"row": map[string]any{"name": "verify"}, "missing": nil,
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
		t.Fatalf("preview did not select verify-only procedures: %s", result.Output)
	}

	disabledArgs := append(append([]string(nil), args...), "--var", "profile_has_verify=false", "--json")
	stdout.Reset()
	stderr.Reset()
	exitCode, err = executePromptsRender(t.Context(), disabledArgs, &stdout, &stderr)
	testutil.FailErr(t, "render disabled preview through CLI", err)
	if exitCode != 0 {
		t.Fatalf("disabled exitCode = %d, stderr = %s", exitCode, stderr.String())
	}
	result = promptsRenderJSON{}
	testutil.FailErr(t, "decode disabled preview JSON", json.Unmarshal(stdout.Bytes(), &result))
	if strings.TrimSpace(result.Output) != "" {
		t.Fatalf("false flags must disable procedures: %s", result.Output)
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
