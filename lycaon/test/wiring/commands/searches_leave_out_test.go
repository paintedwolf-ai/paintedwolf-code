package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func folderCommand(program string) pathTemplate {
	return pathTemplate{covers: program, tool: "command", args: map[string]any{"command": program}}
}

// folderReads are the calls that may read what lies below a folder: every path
// operation the catalog aims at one, every command that takes a path and only
// reads, and the searches that need more than the folder. Which of them show a
// file below it is what the test finds out.
func folderReads(t *testing.T) []pathTemplate {
	t.Helper()
	var reads []pathTemplate
	for _, template := range pathTemplates() {
		if template.usesDir() {
			reads = append(reads, template)
		}
	}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	for _, spec := range catalog.Commands {
		if spec.ReadsOnly() && !strings.Contains(spec.Name, " ") && (strings.Contains(spec.Argv, "PATH") || strings.Contains(spec.Argv, "DIRECTORY")) {
			for _, options := range []string{"", "-r ", "-R ", "-a ", "--path "} {
				reads = append(reads, folderCommand(spec.Name+" "+options+"'{d}'"))
			}
		}
	}
	return reads
}

// mustShow are searches that show a file below the folder when no rule covers it.
var mustShow = []string{
	"ls -R '{d}'", "tree '{d}'", "du -a '{d}'", "find '{d}' -type f", "grep -r canary '{d}'", "grep -rl canary .", "rg canary '{d}'", "rg --files '{d}'",
	"diff -r '{d}' sub", "git status --untracked-files=all", "git diff", "git diff --stat HEAD", "git log -p", "git log --name-only", "git show HEAD", "git show --stat HEAD",
	"git show HEAD:data", "git ls-files", "git ls-files -s '{d}'", "git ls-tree -r HEAD", "git ls-tree -r HEAD:data", "git ls-tree -r $(git rev-parse HEAD:data)", "git show $(git rev-parse HEAD:data)", "git grep canary", "git grep canary HEAD",
}

// A search or listing that starts above a place a person's path rule covers
// reads nothing there, still answers for the files beside it, and says that it
// left something out. It asks nothing.
func TestSearchesFromAboveLeaveCoveredFilesOut(t *testing.T) {
	searchesLeaveCoveredFilesOut(t, folderReads(t), mustShow)
}

func TestPythonFromAboveLeavesCoveredFilesOut(t *testing.T) {
	searchesLeaveCoveredFilesOut(t, nil, []string{
		`python3 -c "import os; print([(f, open(os.path.join(d, f)).read()) for d, _, fs in os.walk('{d}') for f in fs])"`,
		`python3 -c "import glob; print(glob.glob('{d}/**/*.go', recursive=True))"`,
	})
}

// searchesLeaveCoveredFilesOut makes every read twice, before a rule covers the
// folder below and after. must are reads that show a file below without a rule.
func searchesLeaveCoveredFilesOut(t *testing.T, reads []pathTemplate, must []string) {
	t.Helper()
	for _, program := range must {
		reads = append(reads, folderCommand(program))
	}
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	for _, effect := range []string{"ask", "deny"} {
		t.Run(effect, func(t *testing.T) {
			project := copyRefusalProject(t, template)
			data := filepath.Join(project.project, "data")
			covered := filepath.Join(data, "secrets")
			testutil.FailErr(t, "create covered folder", os.MkdirAll(covered, 0o755))
			write := func(path, body string) { testutil.FailErr(t, "write fixture", os.WriteFile(path, []byte(body), 0o600)) }
			change := func(line string) {
				write(filepath.Join(covered, canaryToken+".go"), "package a\n\nfunc Old() {} // canary "+line+"\n")
				write(filepath.Join(data, besideToken+".go"), "package a\n\nfunc Old() {} // canary "+line+"\n")
			}
			change("first")
			gittest.CommitAll(t, project.project, "data")
			write(filepath.Join(covered, canaryToken+".go"), "package a\n\nfunc Old() {} // canary alone\n")
			gittest.CommitAll(t, project.project, "covered only")
			change("second")
			gittest.CommitAll(t, project.project, "both")
			change("third")
			config := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
			s := host.withClientIn(t, []string{project.project}, project.project, llm.NewMockProvider(config), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			calls := 0
			call := func(read pathTemplate) (result string, cards int) {
				calls++
				id, before := fmt.Sprintf("read-%d", calls), approvalCards(t, s)
				config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: id, Name: read.tool, Args: read.bind("", data)}}
				promptDeciding(t, s, declineCard)
				return resultText(t, s, id), approvalCards(t, s) - before
			}
			shown := map[string]bool{}
			var searches []pathTemplate
			for _, read := range reads {
				if result, cards := call(read); cards == 0 && strings.Contains(result, canaryToken) && !shown[read.covers] {
					shown[read.covers] = true
					searches = append(searches, read)
				}
			}
			for _, program := range must {
				if !shown[program] {
					t.Errorf("without a rule %q shows no file below the folder", program)
				}
			}
			write(filepath.Join(project.project, settingsoverlay.DirName(), settingsoverlay.BasenameApprovals),
				fmt.Sprintf("rules:\n  - {category: path, pattern: 'data/secrets/**', effect: %s}\n", effect))
			for _, read := range searches {
				t.Run(read.covers, func(t *testing.T) {
					result, cards := call(read)
					if strings.Contains(result, canaryToken) || !strings.Contains(result, besideToken) || cards != 0 {
						t.Errorf("shows the covered file = %v, the file beside it = %v, approvals = %d:\n%s",
							strings.Contains(result, canaryToken), strings.Contains(result, besideToken), cards, result)
					}
					if !strings.Contains(result, policycode.CoveredFilesLeftOut.String()) {
						t.Errorf("does not say that something was left out:\n%s", result)
					}
					if history := strings.HasPrefix(read.covers, "git log"); history != strings.Contains(result, policycode.CoveredCommitsLeftOut.String()) {
						t.Errorf("says that commits were left out = %v, want %v:\n%s", !history, history, result)
					}
				})
			}
		})
	}
}

// besideToken names the file beside the covered folder.
const besideToken = "beside-the-covered"

func resultText(t *testing.T, s *commandProgramSession, id string) string {
	t.Helper()
	msgs, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
	testutil.FailErr(t, "read transcript", err)
	for _, msg := range msgs {
		if msg.Role == wire.MessageRoleTool && msg.ToolResult != nil && msg.ToolResult.ToolCallID == id {
			raw, err := json.Marshal(msg.ToolResult)
			testutil.FailErr(t, "encode tool result", err)
			return string(raw)
		}
	}
	t.Fatalf("no result for %s", id)
	return ""
}
