package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func writeReleasedPack(t *testing.T, units map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	units["extension.yaml"] = "manifest_version: 1\nid: acme/released\nname: Released\nversion: 1.0.0\ncompatibility:\n  extension_api: \"^1.0.0\"\n" +
		"dependencies:\n  painted-wolf/platform:\n    version: \"^1.0.0\"\n"
	for rel, body := range units {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "create unit folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write unit", os.WriteFile(path, []byte(body), 0o600))
	}
	return dir
}

// runReleasedPack runs one command per turn under an installed released pack.
func runReleasedPack(t *testing.T, units map[string]string, profile string, seeds, commands []string) string {
	t.Helper()
	dir := t.TempDir()
	for _, file := range seeds {
		testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, file), []byte("old\n"), 0o600))
	}
	wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
	script := &wiring.CitableScriptLLM{}
	for _, command := range commands {
		script.Steps = append(script.Steps, wiring.CitableStep{Command: command})
	}
	options := []wiring.Option{wiring.WithLLMClient(script), wiring.WithPackFromARelease(writeReleasedPack(t, units))}
	const workflow = "released-pack-workflow"
	if profile != "" {
		manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
			ID: workflow, Version: "1.0.0", CoordinatorProfile: profile,
			PhaseDefs: []workflowdef.PhaseDef{{ID: "probe", CoordinatorSurface: "implement_investigate", CompleteWhen: "gates_satisfied"}},
		})
		options = append(options, wiring.WithManifestRegistry(map[string]workflowdef.Manifest{workflow + "@1.0.0": manifest}))
	}
	h := wiring.BuildForTest(t, options...)
	h.Start(t)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	if profile == "" {
		wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	} else {
		_, err = h.Workflows.Manager.Starts.StartHuman(h.OwnerCtx(t, t.Context()), sess.ID, wire.StartWorkflowRunRequest{
			WorkflowID: workflow, WorkflowVersion: "1.0.0", Request: "released pack probe",
		})
		testutil.FailErr(t, "start workflow", err)
	}
	h.SeedProgress(t, t.Context(), sess.ID)
	h.SeedDeliveredEditorReads(t, sess.ID, seeds...)
	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "change it")
	testutil.FailErr(t, "prompt", err)
	wiring.WaitForSessionIdleGate(t, h, t.Context(), sess.ID)
	return dir
}

func releasedRule(id, tool, when string) string {
	return "oar: '1.0'\nid: " + id + "\nkind: policy\nanchor: tool.pre_invoke\nselector:\n  tool:\n    - " + tool +
		"\nrequires:\n  profiles:\n    - session\n    - tool\nwhen: " + when + "\neffect: block\nenforcement: enforce\non_error: fail_closed\n" +
		"copy:\n  title: Held\n  what: Held.\n  fix: Ask.\nx-paintedwolf-emit: rule:acme\nx-paintedwolf-message: Held.\n"
}

func assertContent(t *testing.T, dir, file, want string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, file))
	if want == "" {
		if !os.IsNotExist(err) {
			t.Fatalf("%s exists: %q, %v", file, body, err)
		}
		return
	}
	testutil.FailErr(t, "read "+file, err)
	if string(body) != want {
		t.Fatalf("%s = %q, want %q", file, body, want)
	}
}

// A released pack's rule for a retired tool holds the operation that does the
// tool's work now, on the path its condition names, and nothing else.
func TestReleasedPackRulesHoldTheRetiredToolsWork(t *testing.T) {
	units := map[string]string{
		"policy/ACME_DELETE.yaml": releasedRule("ACME_DELETE", "delete", `tool_arg_string("path") == "gone.txt"`),
		"policy/ACME_SPEC.yaml":   releasedRule("ACME_SPEC", "edit", `session_posture == "spec"`),
	}
	seeds := []string{"free.txt", "gone.txt", "removed.txt"}
	commands := []string{"printf 'new\\n' > created.txt", "sed -i 's/old/new/' free.txt", "rm gone.txt", "rm removed.txt"}
	want := map[string]string{"created.txt": "new\n", "free.txt": "new\n", "gone.txt": "old\n", "removed.txt": ""}
	for _, name := range toolcontract.RetiredEditors() {
		file := name + ".txt"
		id := "ACME_" + strings.ToUpper(name)
		units["policy/"+id+".yaml"] = releasedRule(id, name, `session_posture == "build" && tool_arg_string("path") == "`+file+`"`)
		seeds = append(seeds, file)
		commands = append(commands, "sed -i 's/old/new/' "+file)
		want[file] = "old\n"
	}
	dir := runReleasedPack(t, units, "", seeds, commands)
	for file, content := range want {
		assertContent(t, dir, file, content)
	}
}

// A released pack's path-matching rule holds the resolved project-relative path
// across direct, ./, cd subdir, and full-path invocations without confusing
// same-basename files in different folders.
func TestReleasedPackRulePathForms(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir docs", os.MkdirAll(filepath.Join(dir, "docs"), 0o700))
	for _, rel := range []string{"gone.txt", "dot.txt", "abs.txt", "docs/gone.txt", "docs/kept.txt"} {
		testutil.FailErr(t, "seed "+rel, os.WriteFile(filepath.Join(dir, rel), []byte("old\n"), 0o600))
	}
	wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
	units := map[string]string{
		"policy/ACME_HOLD_ROOT.yaml": releasedRule("ACME_HOLD_ROOT", "delete", `tool_arg_string("path") == "gone.txt" || tool_arg_string("path") == "dot.txt" || tool_arg_string("path") == "abs.txt"`),
		"policy/ACME_HOLD_DOCS.yaml": releasedRule("ACME_HOLD_DOCS", "delete", `tool_arg_string("path") == "docs/kept.txt"`),
	}
	script := &wiring.CitableScriptLLM{Steps: []wiring.CitableStep{
		{Command: "rm gone.txt"},
		{Command: "rm ./dot.txt"},
		{Command: "rm " + filepath.Join(dir, "abs.txt")},
		{Command: "cd docs && rm gone.txt"},
		{Command: "cd docs && rm kept.txt"},
	}}
	h := wiring.BuildForTest(t, wiring.WithLLMClient(script), wiring.WithPackFromARelease(writeReleasedPack(t, units)))
	h.Start(t)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	h.SeedProgress(t, t.Context(), sess.ID)
	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "delete across path forms")
	testutil.FailErr(t, "prompt", err)
	wiring.WaitForSessionIdleGate(t, h, t.Context(), sess.ID)
	assertContent(t, dir, "gone.txt", "old\n")
	assertContent(t, dir, "dot.txt", "old\n")
	assertContent(t, dir, "abs.txt", "old\n")
	assertContent(t, dir, "docs/kept.txt", "old\n")
	assertContent(t, dir, "docs/gone.txt", "")
}

// A released pack's profile that denies a retired editor refuses a change to an
// existing file and leaves creation alone. Its grants of retired tools give
// nothing.
func TestReleasedPackProfileDenyHoldsEdits(t *testing.T) {
	dir := runReleasedPack(t, map[string]string{
		"tools/profiles/acme_released.yaml": "id: acme_released\ndescription: Released profile\n" +
			"command_effects: [read_only, mutation, external_exec, network_egress]\n" +
			"tools:\n  command: sticky\n  wait: sticky\n  read: sticky\n  survey_repo: sticky\n" +
			"deny_tools:\n  - " + toolcontract.RetiredEditors()[0] + "\nwait_conditions: [process_done, watch_match, http_ready, port_ready]\n",
	}, "acme_released", []string{"kept.txt"}, []string{"printf 'new\\n' > created.txt", "sed -i 's/old/new/' kept.txt"})
	assertContent(t, dir, "created.txt", "new\n")
	assertContent(t, dir, "kept.txt", "old\n")
}

// A 1.0.x-style approvals store with never_ask and a deny rule for delete holds
// rm in a real session even with prompts off, while a neighbouring command runs.
func TestStored10xApprovalDenyForDeleteHoldsRmWithPromptsOff(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed kept.txt", os.WriteFile(filepath.Join(dir, "kept.txt"), []byte("keep\n"), 0o600))
	overlayDir := filepath.Join(dir, ".paintedwolf")
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlayDir, 0o700))
	testutil.FailErr(t, "write 1.0.x approvals", os.WriteFile(
		filepath.Join(overlayDir, "approvals.yaml"),
		[]byte("never_ask: true\nrules:\n  - category: tool\n    pattern: delete\n    effect: deny\n  - category: tool\n    pattern: copy\n    effect: allow\n"),
		0o600,
	))
	script := &wiring.CitableScriptLLM{Steps: []wiring.CitableStep{
		{Command: "rm kept.txt"},
		{Command: "cp kept.txt copied.txt"},
	}}
	h := wiring.BuildForTest(t, wiring.WithLLMClient(script))
	h.Start(t)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	h.SeedProgress(t, t.Context(), sess.ID)
	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "clean up and copy")
	testutil.FailErr(t, "prompt", err)
	wiring.WaitForSessionIdleGate(t, h, t.Context(), sess.ID)
	assertContent(t, dir, "kept.txt", "keep\n")
	assertContent(t, dir, "copied.txt", "keep\n")
}
