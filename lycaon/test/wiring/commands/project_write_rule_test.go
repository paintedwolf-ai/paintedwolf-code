package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// onlyMetadata are the commands that may leave every file as it was.
var onlyMetadata = regexp.MustCompile(`^(touch|chmod|chown)\b`)

// A project's own rule against writes holds for every path operation that
// changes a file of the project without it, and for no other.
func TestAProjectRuleHoldsForEveryChange(t *testing.T) {
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	for _, call := range coveredCalls() {
		call.whole = true
		t.Run(call.covers, func(t *testing.T) {
			free, changes, _, _ := call.run(t, host, template, coveredPlaces[0], "", approveCard)
			held, kept, _, cards := call.run(t, host, template, coveredPlaces[0], projectRule, approveCard)
			if len(kept) > 0 {
				t.Errorf("changed = %v: %s", kept, describePath(t, held, call.pathTemplate))
			}
			code := refusalCode(t, held, call.pathTemplate)
			program, _ := call.args["command"].(string)
			if len(changes) > 0 {
				if cards != 0 {
					t.Errorf("%d approvals came before the refusal", cards)
				}
				if code != "APPROVAL_RULE_DENIED" {
					t.Errorf("code = %q for changes %v: %s", code, changes, describePath(t, held, call.pathTemplate))
				}
				if programEntry(call.tool) {
					requireProjectRule(t, held.outcome(t, "witness-1").Refusal.Feedback)
				}
				return
			}
			if programEntry(call.tool) && !onlyMetadata.MatchString(program) && (code != "" || held.outcome(t, "witness-1").Status != free.outcome(t, "witness-1").Status) {
				t.Errorf("code = %q for a call that changes nothing: %s", code, describePath(t, held, call.pathTemplate))
			}
		})
	}
}

func requireProjectRule(t *testing.T, feedback string) {
	t.Helper()
	if !strings.Contains(feedback, "PROJECT_DENY_WRITE") || !strings.Contains(feedback, "This project is read-only.") ||
		!strings.Contains(feedback, filepath.Join("rules", "rules.yaml")) {
		t.Errorf("the refusal does not carry the project's rule: %s", feedback)
	}
}

// The rule holds for a program that the host starts, and for Python, while both
// still read the project and write outside it.
func TestAProjectRuleHoldsForPrograms(t *testing.T) {
	for name, program := range map[string]struct {
		tool, argument, source string
		python                 bool
	}{
		"started program": {tool: "command", argument: "command", source: `sh -c 'cat notes.txt; printf kept > "$TMPDIR/kept.txt"; printf changed > notes.txt'`},
		"python": {tool: "python", argument: "code", python: true,
			source: "print(open('notes.txt').read())\nopen('notes.txt', 'w').write('changed')"},
	} {
		t.Run(name, func(t *testing.T) {
			confine.RequireRefusalReports(t)
			t.Setenv("LYCAON_SANDBOX", "on")
			admissiontest.Enable(t)
			p := newProgramHost(t, gate.PostureBalanced)
			if program.python {
				requirePythonHTTPRuntime(t, &secretSinkRun{h: p.h})
			}
			dir := newSeededGitWorkDir(t)
			notes := filepath.Join(dir, "notes.txt")
			testutil.FailErr(t, "seed notes", os.WriteFile(notes, []byte("before\n"), 0o644))
			rules := filepath.Join(dir, settingsoverlay.DirName(), "rules")
			testutil.FailErr(t, "create the rules folder", os.MkdirAll(rules, 0o755))
			testutil.FailErr(t, "write the project rule", os.WriteFile(filepath.Join(rules, "rules.yaml"),
				[]byte("rules:\n  - when: tool_is_write and posture_is_build\n    code: PROJECT_DENY_WRITE\n    message: This project is read-only.\n"), 0o600))
			s := p.withClientAt(t, dir, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done.",
				ToolCalls: []llm.MockToolCall{{ID: "witness-1", Name: program.tool, Args: map[string]any{program.argument: program.source}}}}}}), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			if cards := allowEveryCard(t, s); len(cards) != 0 {
				t.Errorf("%d approvals: %+v", len(cards), cards)
			}
			requireFileState(t, notes, "before\n")
			delivered, ok := findWitnessResult(t, s)
			if !ok {
				t.Fatal("the program has no result")
			}
			result, err := json.Marshal(delivered)
			testutil.FailErr(t, "encode the result", err)
			if !strings.Contains(string(result), "before") {
				t.Errorf("the program did not read the file: %s", result)
			}
			requireProjectRule(t, string(result))
		})
	}
}
