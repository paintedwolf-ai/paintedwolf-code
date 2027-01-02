package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// sameContent are the writing commands that may leave every file as it was.
var sameContent = regexp.MustCompile(`^(touch|chmod|chown|cp)\b`)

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
				// A tool that only writes is not offered under the rule, so the
				// model cannot call it.
				_, called := findWitnessResult(t, held)
				if code != "APPROVAL_RULE_DENIED" && (called || programEntry(call.tool)) {
					t.Errorf("code = %q for changes %v: %s", code, changes, describePath(t, held, call.pathTemplate))
				}
				if programEntry(call.tool) && code != "" {
					requireProjectRule(t, held.outcome(t, "witness-1").Refusal.Feedback)
				}
				return
			}
			if programEntry(call.tool) && !sameContent.MatchString(program) && (code != "" || held.outcome(t, "witness-1").Status != free.outcome(t, "witness-1").Status) {
				t.Errorf("code = %q for a call that changes nothing: %s", code, describePath(t, held, call.pathTemplate))
			}
		})
	}
}

// A project's own rule against writes holds every change the catalog declares
// where it reaches a file, whatever makes it. TestRefusedOperationsLeaveTheWorldUnchanged
// keeps a witness for each.
func TestAProjectRuleHoldsForEveryDeclaredChange(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("fetched\n")) }))
	t.Cleanup(server.Close)
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	none := func(refusalWitness) string { return "" }
	for _, w := range mutatingWitnesses(t, server.URL) {
		t.Run(w.covers, func(t *testing.T) {
			host := host
			if w.launches {
				host = newSandboxedProgramHost(t)
			}
			before, after, _, _ := runWitness(t, host, w, refusalMode{rules: none, decide: approveCard}, template)
			changes := changedEntries("project", before.project, after.project)
			before, after, held, offered := runWitness(t, host, w, refusalMode{rules: none, decide: approveCard,
				prepare: func(t *testing.T, project string) { writeProjectRule(t, project, "tool_is_write") }}, template)
			if kept := changedEntries("project", before.project, after.project); len(kept) > 0 {
				t.Errorf("changed = %v: %s", kept, describeWitness(t, held, w))
			}
			if w.tool == "command" && !slices.Contains(offered, w.tool) {
				t.Errorf("the write rule hides %s, which also reads: %v", w.tool, offered)
			}
			if len(changes) > 0 && programEntry(w.tool) {
				requireProjectRule(t, describeWitness(t, held, w))
			}
		})
	}
}

// newSandboxedProgramHost builds a host that holds started programs in the
// sandbox, which is what keeps one from writing.
func newSandboxedProgramHost(t *testing.T) *programHost {
	t.Helper()
	confinefixture.RequireRefusalReports(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	admissiontest.Enable(t)
	return newProgramHost(t, gate.PostureBalanced)
}

// writeProjectRule gives the project its own rule against the calls that when selects.
func writeProjectRule(t *testing.T, project, when string) {
	t.Helper()
	rules := filepath.Join(project, settingsoverlay.DirName(), "rules")
	testutil.FailErr(t, "create the rules folder", os.MkdirAll(rules, 0o755))
	testutil.FailErr(t, "write the project rule", os.WriteFile(filepath.Join(rules, "rules.yaml"),
		fmt.Appendf(nil, "rules:\n  - {when: %s, code: PROJECT_DENY_WRITE, message: This project is read-only.}\n", when), 0o600))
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
			p := newSandboxedProgramHost(t)
			if program.python {
				requirePythonHTTPRuntime(t, &secretSinkRun{h: p.h})
			}
			dir := newSeededGitWorkDir(t)
			notes := filepath.Join(dir, "notes.txt")
			testutil.FailErr(t, "seed notes", os.WriteFile(notes, []byte("before\n"), 0o644))
			writeProjectRule(t, dir, "tool_is_write and posture_is_build")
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
