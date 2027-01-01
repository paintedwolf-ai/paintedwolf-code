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
// read the catalog aims at one, every command that takes a path and only
// reads, and the searches that need more than the folder. Which of them show a
// file below it is what the test finds out.
func folderReads(t *testing.T) []pathTemplate {
	t.Helper()
	var reads []pathTemplate
	for _, template := range pathTemplates() {
		// Mutating templates run on their own copies in coveredCall.run.
		// A commit or a stash here would change later reads.
		switch template.covers {
		case "mkdir", "extract_archive", "git_commit", "git_checkout", "git_merge", "git_restore", "git_stash":
			continue
		}
		if template.usesDir() {
			reads = append(reads, template)
		}
	}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	for _, spec := range catalog.Commands {
		if spec.ReadsOnly() && !strings.Contains(spec.Name, " ") && (strings.Contains(spec.Argv, "PATH") || strings.Contains(spec.Argv, "DIRECTORY")) {
			reads = append(reads, folderCommand(spec.Name+" '{d}'"))
			// Undeclared options can dispatch to an external program.
			for _, form := range spec.Forms {
				for _, option := range form.Spellings {
					switch option {
					case "-r", "-R", "-a", "--path":
						if form.Arity == 0 || option == "--path" {
							reads = append(reads, folderCommand(spec.Name+" "+option+" '{d}'"))
						}
					}
				}
			}
		}
	}
	return reads
}

// mustShow are searches, listings and archives that show a file or folder below the
// folder when no rule covers it. A copy asks instead of leaving out.
var mustShow = []string{
	"ls -R '{d}'", "tree '{d}'", "du -a '{d}'", "find '{d}' -type f", "grep -r canary '{d}'", "grep -rl canary .", "rg canary '{d}'", "rg --files '{d}'",
	"diff -r '{d}' sub", "tar -cf all.tar '{d}'; tar -tf all.tar; rm all.tar",
	"zip -q -r all.zip '{d}'; unzip -l all.zip; rm all.zip", "ls -R '{d}' | sort",
	"git status --untracked-files=all", "git diff", "git diff --stat HEAD", "git diff --cached", "git diff --cached --stat", "git diff HEAD -- ':(top)data'",
	"git log -p", "git log --name-only", "git log -p -- 'data/*.go'", "git show HEAD", "git show --stat HEAD", "git show HEAD^{tree} HEAD:data HEAD",
	"git show HEAD:data", "git show folder-tag", "git show nested-folder-tag", "git ls-tree -r folder-tag", "git grep canary folder-tag", "git cat-file -p HEAD:data", "git stash show", "git ls-files", "git ls-files -s '{d}'", "git ls-tree -r HEAD", "git ls-tree -r HEAD:data",
	"git grep canary", "git grep canary HEAD", "git grep canary HEAD:data", "git grep canary -- 'data'",
	"git diff HEAD~2:data HEAD:data", "git diff $(git rev-parse HEAD~2:data) $(git rev-parse HEAD:data)",
	"git ls-tree -r $(git rev-parse HEAD:data)", "git show $(git rev-parse HEAD:data)", "git grep canary $(git rev-parse HEAD:data)",
}

// A search or listing that starts above a place a person's path rule covers
// reads nothing there, still answers for the files beside it, and says that it
// left something out. It asks nothing.
func TestSearchesFromAboveLeaveCoveredFilesOut(t *testing.T) {
	searchesLeaveCoveredFilesOut(t, folderReads(t), folderCommands(mustShow...))
}

func folderCommands(programs ...string) []pathTemplate {
	var out []pathTemplate
	for _, program := range programs {
		out = append(out, folderCommand(program))
	}
	return out
}

// searchesLeaveCoveredFilesOut makes every read twice, before a rule covers the
// folder below and after. must are reads that show a file below without a rule.
func searchesLeaveCoveredFilesOut(t *testing.T, reads []pathTemplate, must []pathTemplate) {
	t.Helper()
	reads = append(reads, must...)
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	for _, effect := range []string{"ask", "deny"} {
		t.Run(effect, func(t *testing.T) {
			project := copyRefusalProject(t, template)
			data := filepath.Join(project.project, "data")
			covered := filepath.Join(data, canaryToken)
			testutil.FailErr(t, "create covered folder", os.MkdirAll(covered, 0o755))
			write := func(path, body string) { testutil.FailErr(t, "write fixture", os.WriteFile(path, []byte(body), 0o600)) }
			change := func(line string) {
				write(filepath.Join(covered, canaryToken+".go"), "package a\n\nfunc Old() {} // canary "+line+"\n")
				write(filepath.Join(data, besideToken+".go"), "package a\n\nfunc Old() {} // canary "+line+" beside\n")
			}
			change("first")
			gittest.CommitAll(t, project.project, "data")
			write(filepath.Join(covered, canaryToken+".go"), "package a\n\nfunc Old() {} // canary alone\n")
			gittest.CommitAll(t, project.project, "covered only")
			change("second")
			gittest.CommitAll(t, project.project, "both")
			gittest.Run(t, project.project, "tag", "-a", "folder-tag", "-m", "data folder", "HEAD:data")
			gittest.Run(t, project.project, "tag", "-a", "nested-folder-tag", "-m", "another annotation", "folder-tag")
			change("stashed")
			gittest.Run(t, project.project, "stash", "push", "-q")
			change("staged")
			gittest.Run(t, project.project, "add", "data")
			change("third")
			// A plain du reports directories, not individual regular files.
			testutil.FailErr(t, "create visible sibling", os.Mkdir(filepath.Join(data, besideToken), 0o755))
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
			state := func() string {
				return gittest.Run(t, project.project, "rev-parse", "HEAD") + gittest.Run(t, project.project, "diff", "HEAD", "--", "data")
			}
			initial := state()
			shown := map[string]bool{}
			var searches []pathTemplate
			for _, read := range reads {
				if result, cards := call(read); cards == 0 && strings.Contains(result, canaryToken) && strings.Contains(result, besideToken) && !shown[read.covers] {
					shown[read.covers] = true
					searches = append(searches, read)
				}
			}
			if after := state(); after != initial {
				t.Fatalf("folder reads changed the fixture from %s to %s", initial, after)
			}
			for _, read := range must {
				if !shown[read.covers] {
					t.Errorf("without a rule %q shows no file below the folder", read.covers)
				}
			}
			write(filepath.Join(project.project, settingsoverlay.DirName(), settingsoverlay.BasenameApprovals),
				fmt.Sprintf("rules:\n  - {category: path, pattern: 'data/pw-out*/**', effect: %s}\n", effect))
			if shown["git log -p"] {
				visible := strings.TrimSpace(gittest.Run(t, project.project, "rev-parse", "HEAD:data/"+besideToken+".go"))
				for _, form := range []string{"git show ", "git cat-file -p "} {
					if result, cards := call(folderCommand(form + visible)); cards != 0 || !strings.Contains(result, "canary second") {
						t.Errorf("%s of an uncovered file raised %d approvals: %s", form, cards, result)
					}
				}
			}
			for _, read := range searches {
				t.Run(read.covers, func(t *testing.T) {
					raw, cards := call(read)
					var outcome wire.ToolResult
					testutil.FailErr(t, "decode the search result", json.Unmarshal([]byte(raw), &outcome))
					// The feedback after the output names what was left out.
					result, feedback, _ := strings.Cut(outcome.Content, "\n>>> Tool feedback")
					if strings.Contains(result, canaryToken) || !strings.Contains(result, besideToken) || cards != 0 {
						t.Errorf("shows the covered file = %v, the file beside it = %v, approvals = %d:\n%s",
							strings.Contains(result, canaryToken), strings.Contains(result, besideToken), cards, result)
					}
					for _, fact := range outcome.Feedback {
						if fact.Code != policycode.FilesLeftOut.String() {
							continue
						}
						if read.covers == "git log -p" || read.covers == "git log --name-only" {
							if count := fact.Details["left_out_commits"]; count != float64(1) {
								t.Errorf("omitted commits = %v, want only the covered commit", count)
							}
						}
						return
					}
					if !strings.Contains(feedback, policycode.PathRuleLeftOut.String()) || !strings.Contains(feedback, canaryToken) {
						t.Errorf("does not say what it left out: %s", raw)
					}
				})
			}
			if shown["git log -p"] {
				checkSharedTree(t, project.project, effect, call)
			}
		})
	}
}

// Naming a folder and its hash together must not give the named folder
// the visibility of another folder with the same contents.
func checkSharedTree(t *testing.T, root, effect string, call func(pathTemplate) (string, int)) {
	t.Helper()
	for _, dir := range []string{"scoped", "open"} {
		testutil.FailErr(t, "create shared tree", os.Mkdir(filepath.Join(root, dir), 0o755))
		for _, name := range []string{"hidden.go", "neighbor.go"} {
			testutil.FailErr(t, "write shared file", os.WriteFile(filepath.Join(root, dir, name), []byte("package shared\n"), 0o600))
		}
	}
	gittest.CommitAll(t, root, "two copies")
	testutil.FailErr(t, "cover one child", os.WriteFile(filepath.Join(root, settingsoverlay.DirName(), settingsoverlay.BasenameApprovals),
		fmt.Appendf(nil, "rules:\n  - {category: path, pattern: 'scoped/hidden.go', effect: %s}\n", effect), 0o600))
	hash := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD:scoped"))
	for _, command := range []string{"git show ", "git grep shared "} {
		for _, words := range []string{"HEAD:scoped " + hash, hash + " HEAD:scoped"} {
			raw, cards := call(folderCommand(command + words))
			var result wire.ToolResult
			testutil.FailErr(t, "read shared tree", json.Unmarshal([]byte(raw), &result))
			out := decodeProgramOutcomeFromToolResult(t, result.Content)
			if cards != 0 || strings.Count(out.Stdout, "hidden.go") != 1 || strings.Count(out.Stdout, "neighbor.go") != 2 {
				t.Errorf("%s%s raised %d cards, output %q", command, words, cards, out.Stdout)
			}
		}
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

func pythonTemplate(code string) pathTemplate {
	return pathTemplate{covers: code, tool: "python", args: map[string]any{"code": code}}
}

// A walk of the bundled Python passes over covered files as a search does,
// whether the python tool or a command starts it.
func TestPortablePythonFromAboveLeavesCoveredFilesOut(t *testing.T) {
	requirePythonRuntime(t, newProgramHost(t).h.Commands.PortablePython())
	searchesLeaveCoveredFilesOut(t, nil, []pathTemplate{
		pythonTemplate(`import os; print([(f, open(os.path.join(d, f)).read()) for d, _, fs in os.walk('{d}') for f in fs])`),
		pythonTemplate(`import glob; print(glob.glob('{d}/**/*.go', recursive=True))`),
		folderCommand("cat > test_walk.py <<'EOF'\nimport os\ndef test_walk():\n    print([(f, open(os.path.join(d, f)).read()) for d, _, fs in os.walk('{d}') for f in fs])\nEOF\npytest -q -s test_walk.py"),
	})
}

// A program that opens a covered file asks at that file, once however often it
// opens it. A declined card and a deny rule end the program.
func TestPortablePythonAsksAtTheCoveredFileItOpens(t *testing.T) {
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	requirePythonRuntime(t, host.h.Commands.PortablePython())
	const twice = "open('{f}').read(); print(open('{f}').read())"
	calls := []coveredCall{
		{pathTemplate: pythonTemplate(twice)},
		{pathTemplate: folderCommand("cat > test_read.py <<'EOF'\ndef test_read():\n    " + twice + "\nEOF\npytest -q -s test_read.py")},
	}
	for _, answer := range []struct {
		name, effect string
		decide       func(*testing.T, *commandProgramSession, wire.CheckpointEvent)
		cards        int
		code         policycode.Code
	}{
		{name: "approved", effect: "ask", decide: approveCard, cards: 1},
		{name: "declined", effect: "ask", decide: declineCard, cards: 1, code: policycode.ApprovalDenied},
		{name: "denied", effect: "deny", decide: approveCard, code: policycode.ApprovalRuleDenied},
	} {
		for _, call := range calls {
			t.Run(answer.name+"/"+call.tool, func(t *testing.T) {
				s, changed, delivered, cards := call.run(t, host, template, coveredPlaces[0], answer.effect, answer.decide)
				result := resultText(t, s, "witness-1")
				if delivered != answer.code.IsZero() || len(changed) > 0 || cards != answer.cards {
					t.Errorf("delivered = %v, changed = %v, approvals = %d:\n%s", delivered, changed, cards, result)
				}
				if !answer.code.IsZero() && !strings.Contains(result, answer.code.String()) {
					t.Errorf("does not say %s:\n%s", answer.code, result)
				}
			})
		}
	}
	for _, tc := range []struct {
		name, code, pattern string
		links               map[string]string
		// changes is set for a program that also changes the file, which asks
		// again when its change is known.
		changes bool
	}{
		{name: "append and read back", code: "f = open('box/private/key.txt', 'a'); f.write('more\\n'); f.close(); print(open('box/private/key.txt').read())", pattern: "box/private", changes: true},
		{name: "rename and read", code: "import os; os.rename('box/private/key.txt', 'moved.txt'); print(open('moved.txt').read())", pattern: "box/private", changes: true},
		{name: "link to a ruled file", code: "print(open('alias.txt').read())", pattern: "box/private", links: map[string]string{"alias.txt": "box/private/key.txt"}},
		{name: "ruled link", code: "print(open('alias.txt').read())", pattern: "alias.txt", links: map[string]string{"alias.txt": "box/private/key.txt"}},
	} {
		for _, answer := range []struct {
			name, effect string
			approve      bool
			code         policycode.Code
		}{
			{name: "approved", effect: "ask", approve: true},
			{name: "declined", effect: "ask", code: policycode.ApprovalDenied},
			{name: "denied", effect: "deny", code: policycode.ApprovalRuleDenied},
		} {
			t.Run(tc.name+"/"+answer.name, func(t *testing.T) {
				chat := host.withClient(t, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
					Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: toolcontract.ToolPython, Args: map[string]any{"code": tc.code}}}, FollowUpText: "Program finished.",
				}}}), wire.CreateSessionRequest{}, pathRule(tc.pattern, answer.effect))
				chat.h.SeedProgress(t, t.Context(), chat.session)
				c := ruledCall{chat, func() error { return chat.prompt(t.Context()) }}
				c.add(t, boxFiles)
				c.link(t, tc.links)
				cards := 0
				testutil.FailErr(t, "run", <-c.cards(t, func(card wire.CheckpointEvent) bool {
					cards++
					c.answer(t, card, answer.approve)
					return true
				}))
				got := c.result(t)
				if answer.approve {
					t.Logf("%d cards", cards)
					if cards < 1 || cards > 2 || cards > 1 && !tc.changes || !strings.Contains(got, closedText) {
						t.Errorf("%d cards: %s", cards, got)
					}
					return
				}
				asked := 1
				if answer.effect == "deny" {
					asked = 0
				}
				if cards != asked || strings.Contains(got, closedText) || !strings.Contains(got, answer.code.String()) {
					t.Errorf("%d cards, want %d and %s: %s", cards, asked, answer.code, got)
				}
				if kept, err := os.ReadFile(filepath.Join(c.dir, "box", "private", "key.txt")); err != nil || string(kept) != boxFiles["box/private/key.txt"] {
					t.Errorf("the file holds %q, %v", kept, err)
				}
			})
		}
	}
}
