package commands

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

// shippedRule is one shipped rule by the names a card cites it with.
type shippedRule struct{ pack, title string }

func readShippedRule(t *testing.T, pack, slug string) shippedRule {
	t.Helper()
	data, err := config.Read(config.DetectionPacksDir.Join(pack, "rules", slug+".yml"))
	testutil.FailErr(t, "read rule "+slug, err)
	var rule struct {
		Title string `yaml:"title"`
	}
	testutil.FailErr(t, "parse rule "+slug, yaml.Unmarshal(data, &rule))
	return shippedRule{pack: pack, title: rule.Title}
}

// protectedFiles returns, for each shipped rule on a written file, one file of
// the home folder its own cases declare.
func protectedFiles(t *testing.T) map[shippedRule]string {
	t.Helper()
	const pack = "structured-action-outcomes"
	data, err := config.Read(config.DetectionPacksDir.Join(pack, detectionpack.PackFixturesFile))
	testutil.FailErr(t, "read rule cases", err)
	corpus, err := detectionpack.ParseFixtures(data)
	testutil.FailErr(t, "parse rule cases", err)
	files := map[shippedRule]string{}
	for _, row := range corpus.Fixtures {
		for _, positive := range row.Positive {
			if len(positive.WrittenFiles) == 0 {
				continue
			}
			if rel, ok := strings.CutPrefix(positive.WrittenFiles[0], "~/"); ok {
				files[readShippedRule(t, pack, row.Rule)] = rel
				break
			}
		}
	}
	if len(files) == 0 {
		t.Fatal("no shipped rule protects a file of the home folder")
	}
	return files
}

// citedRules adds every rule an approval names to those already named.
func citedRules(cited map[shippedRule]bool, plan wire.ApprovalPlan) {
	var title string
	for _, fact := range plan.Presentation.Cited {
		switch fact.Key {
		case "detection.rule":
			title = fact.Value
		case "detection.pack":
			cited[shippedRule{pack: fact.Value, title: title}] = true
		}
	}
}

// answeredRules runs the session's prompt, allows every approval it asks for
// once, and returns the rules those approvals cite.
func answeredRules(t *testing.T, s *commandProgramSession) map[shippedRule]bool {
	t.Helper()
	cited := map[shippedRule]bool{}
	for _, plan := range allowEveryCard(t, s) {
		citedRules(cited, plan)
	}
	return cited
}

func entryState(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return gone
	}
	testutil.FailErr(t, "stat "+path, err)
	body, err := os.ReadFile(path)
	testutil.FailErr(t, "read "+path, err)
	return fmt.Sprintf("%o %q", info.Mode().Perm(), body)
}

// seedProtected puts every protected file into the home folder, or only its
// folder, and returns the state each starts in.
func seedProtected(t *testing.T, home string, files map[shippedRule]string, absent bool) map[string]string {
	t.Helper()
	before := map[string]string{}
	for _, rel := range files {
		path := filepath.Join(home, rel)
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "seed file", os.WriteFile(path, []byte("alpha\n"), 0o644))
		testutil.FailErr(t, "seed mode", os.Chmod(path, 0o644))
		if absent {
			testutil.FailErr(t, "remove seed", os.Remove(path))
		}
		before[rel] = entryState(t, path)
	}
	return before
}

func commandPerFile(line string) func([]string) (string, map[string]any) {
	return func(paths []string) (string, map[string]any) {
		lines := make([]string, len(paths))
		for i, path := range paths {
			lines[i] = fmt.Sprintf(line, "'"+path+"'")
		}
		return "command", map[string]any{"command": strings.Join(lines, "\n")}
	}
}

// No protected file changes before a person allowed its own rule, whatever
// program changes it, and none changes after a refusal. Reading one raises no
// rule about writing it.
func TestNoProtectedFileChangesBeforeItsRuleAsks(t *testing.T) {
	home := outsideCommandFolder(t)
	t.Setenv("HOME", home)
	files := protectedFiles(t)
	p := newProgramHost(t, gate.PostureBalanced)
	python := func(line string) func([]string) (string, map[string]any) {
		return func(paths []string) (string, map[string]any) {
			return "python", map[string]any{"code": "import os\n" + fmt.Sprintf(line, paths[0])}
		}
	}
	for name, action := range map[string]struct {
		call           func([]string) (string, map[string]any)
		absent, writes bool
		// single gives every file a run of its own: one refused path ends a
		// Python run.
		single bool
	}{
		"edit in place":  {call: commandPerFile("sed -i 's/alpha/beta/' %s"), writes: true},
		"copy onto":      {call: commandPerFile("cp notes.txt %s"), writes: true},
		"new file":       {call: commandPerFile("cp notes.txt %s"), absent: true, writes: true},
		"redirect":       {call: commandPerFile("echo beta > %s"), writes: true},
		"remove":         {call: commandPerFile("rm %s"), writes: true},
		"move away":      {call: commandPerFile("mv %s moved.txt"), writes: true},
		"change mode":    {call: commandPerFile("chmod 700 %s"), writes: true},
		"read":           {call: commandPerFile("cat %s")},
		"copy from":      {call: commandPerFile("cp %s copied.txt")},
		"python write":   {call: python("open(%q, 'w').write('beta\\n')"), writes: true, single: true},
		"python new":     {call: python("open(%q, 'w').write('beta\\n')"), absent: true, writes: true, single: true},
		"python removal": {call: python("os.remove(%q)"), writes: true, single: true},
		"python read":    {call: python("print(open(%q).read())"), single: true},
	} {
		for _, decline := range []bool{true, false} {
			t.Run(name+map[bool]string{true: "/declined", false: "/allowed"}[decline], func(t *testing.T) {
				if action.single {
					requirePythonHTTPRuntime(t, &secretSinkRun{h: p.h})
				}
				testutil.FailErr(t, "seed notes", os.WriteFile(filepath.Join(home, "notes.txt"), []byte("beta\n"), 0o644))
				before := seedProtected(t, home, files, action.absent)
				var runs [][]string
				for _, rel := range files {
					if action.single || len(runs) == 0 {
						runs = append(runs, nil)
					}
					runs[len(runs)-1] = append(runs[len(runs)-1], filepath.Join(home, rel))
				}
				allowed := map[shippedRule]bool{}
				requireAllowed := func() {
					for rule, rel := range files {
						if entryState(t, filepath.Join(home, rel)) != before[rel] && !allowed[rule] {
							t.Errorf("%s changed and nobody allowed %q", rel, rule.title)
						}
					}
				}
				for _, paths := range runs {
					tool, args := action.call(paths)
					model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
						Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: tool, Args: args}}, FollowUpText: "Done.",
					}}})
					s := p.withClientAt(t, home, model, wire.CreateSessionRequest{}, "")
					s.h.SeedProgress(t, t.Context(), s.session)
					answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string {
						requireAllowed()
						cited := map[shippedRule]bool{}
						citedRules(cited, plan)
						for rule := range cited {
							if _, protects := files[rule]; protects && !action.writes {
								t.Errorf("reading raised %q", rule.title)
							}
							allowed[rule] = allowed[rule] || !decline
						}
						if decline {
							return ""
						}
						return onceOptionID(plan)
					}, func() {})
					requireAllowed()
				}
				for _, rel := range files {
					if changed := entryState(t, filepath.Join(home, rel)) != before[rel]; changed != (action.writes && !decline) {
						t.Errorf("%s changed = %t", rel, changed)
					}
				}
			})
		}
	}
}

// A rule knows its file by any name that leads to it: through a link, with the
// home folder behind a link, or in other letters where the filesystem does not
// tell them apart. Elsewhere other letters are another file.
func TestAProtectedFileIsKnownByAnyName(t *testing.T) {
	home, beside := outsideCommandFolder(t), outsideCommandFolder(t)
	link := filepath.Join(beside, "link")
	testutil.FailErr(t, "link to the home folder", os.Symlink(home, link))
	files := protectedFiles(t)
	upper := func(rel string) string { return filepath.Join(home, strings.ToUpper(rel)) }
	for name, form := range map[string]struct {
		home  string
		path  func(string) string
		knows bool
	}{
		"through a link":     {home, func(rel string) string { return filepath.Join(link, rel) }, true},
		"home behind a link": {link, func(rel string) string { return filepath.Join(home, rel) }, true},
		"other letters":      {home, upper, confine.FoldsCase(home)},
	} {
		for _, absent := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/existing", true: "/new"}[absent], func(t *testing.T) {
				t.Setenv("HOME", form.home)
				p := newProgramHost(t, gate.PostureBalanced)
				seedProtected(t, home, files, absent)
				var paths []string
				for _, rel := range files {
					path := form.path(rel)
					testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
					paths = append(paths, path)
				}
				_, args := commandPerFile("echo beta > %s")(paths)
				s := p.withClientAt(t, home, programModel(args), wire.CreateSessionRequest{}, "")
				s.h.SeedProgress(t, t.Context(), s.session)
				cited := answeredRules(t, s)
				for rule, rel := range files {
					requireFileState(t, form.path(rel), "beta\n")
					if cited[rule] != form.knows {
						t.Errorf("%q cited = %t for %s", rule.title, cited[rule], form.path(rel))
					}
				}
			})
		}
	}
}

// Ordinary work beside the protected files asks nothing.
func TestOrdinaryWorkRaisesNoRule(t *testing.T) {
	for name, program := range map[string]string{
		"remove a build folder in a script": "bash -c 'cd web && rm -rf dist'",
		"restore a file":                    "git checkout -- README.md",
		"unstage a protected file":          "git reset -- .zshrc",
		"restore its index":                 "git restore --staged .zshrc",
	} {
		t.Run(name, func(t *testing.T) {
			dir := newSeededGitWorkDir(t)
			t.Setenv("HOME", dir)
			testutil.FailErr(t, "seed build folder", os.MkdirAll(filepath.Join(dir, "web", "dist", "leaf"), 0o755))
			testutil.FailErr(t, "seed protected file", os.WriteFile(filepath.Join(dir, ".zshrc"), []byte("alpha\n"), 0o644))
			testutil.FailErr(t, "change a file", os.WriteFile(filepath.Join(dir, "README.md"), []byte("changed\n"), 0o644))
			gittest.Run(t, dir, "add", ".zshrc")
			p := newProgramHost(t, gate.PostureBalanced)
			s := p.withClientAt(t, dir, programModel(map[string]any{"command": program}), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			if cards := allowEveryCard(t, s); len(cards) != 0 {
				t.Errorf("%d approvals: %+v", len(cards), cards)
			}
			if outcome := s.outcome(t, "program-1"); outcome.Status != 0 {
				t.Errorf("the command failed: %+v", outcome)
			}
			requireFileState(t, filepath.Join(dir, ".zshrc"), "alpha\n")
		})
	}
}

// A rule on arguments or on a pipeline sees a command wherever it runs: as a
// built-in or an installed program, beside a pipe, and in a shell's script.
func TestCommandRulesSeeTheStageThatRuns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "install.sh") {
			_, _ = io.WriteString(w, "echo installed\n")
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	push, download := "git push "+server.URL+"/repo.git HEAD:main", "curl -s "+server.URL+"/install.sh"
	outside := outsideCommandFolder(t)
	p := newProgramHost(t, gate.PostureBalanced)
	for name, tc := range map[string]struct{ program, pack, rule string }{
		"push":                    {program: push},
		"forced push":             {push + " --force", "publish-release", "git-force-push"},
		"forced push in a script": {"bash -c '" + push + " --force'", "publish-release", "git-force-push"},
		"download piped to sort":  {program: download + " | sort"},
		"download piped to sh":    {download + " | sh", "supply-chain", "download-piped-to-shell"},
		"built-in removal":        {"rm -rf '" + filepath.Join(outside, "tree") + "'", "command-destructive", "recursive-delete"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newSeededGitWorkDir(t)
			testutil.FailErr(t, "seed tree", os.MkdirAll(filepath.Join(outside, "tree", "leaf"), 0o755))
			s := p.withClientAt(t, dir, programModel(map[string]any{"command": tc.program}), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			if !grantLoopbackConnect(s.h, s.session, []uint16{uint16(port)}, "listener-"+s.session) {
				t.Fatal("grant the listener")
			}
			cited := answeredRules(t, s)
			if tc.rule == "" {
				if len(cited) != 0 {
					t.Fatalf("a harmless command raised %+v", cited)
				}
				return
			}
			if !cited[readShippedRule(t, tc.pack, tc.rule)] {
				t.Fatalf("%s did not ask; cited %+v", tc.rule, cited)
			}
		})
	}
}

// native-git-restore selects on WrittenFile: restoring a file in the worktree
// asks, while restoring only the Git index does not.
func TestNativeGitRestoreAsksForWorktreeNotIndex(t *testing.T) {
	restoreRule := readShippedRule(t, "structured-action-outcomes", "native-git-restore")
	for name, tc := range map[string]struct {
		program string
		wantAsk bool
	}{
		"worktree restore asks": {
			program: "git restore README.md",
			wantAsk: true,
		},
		"index-only restore does not ask": {
			program: "git restore --staged README.md",
			wantAsk: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newSeededGitWorkDir(t)
			readme := filepath.Join(dir, "README.md")
			testutil.FailErr(t, "stage edit", os.WriteFile(readme, []byte("staged\n"), 0o644))
			gittest.Run(t, dir, "add", "README.md")
			testutil.FailErr(t, "worktree edit", os.WriteFile(readme, []byte("dirty\n"), 0o644))

			p := newProgramHost(t, gate.PostureBalanced)
			s := p.withClientAt(t, dir, programModel(map[string]any{"command": tc.program}), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			cards := allowEveryCard(t, s)
			if tc.wantAsk {
				if len(cards) == 0 {
					t.Fatalf("worktree git_restore asked 0 times, want %q", restoreRule.title)
				}
				cited := map[shippedRule]bool{}
				for _, plan := range cards {
					citedRules(cited, plan)
				}
				if !cited[restoreRule] {
					t.Fatalf("worktree git_restore cited %+v, want %+v", cited, restoreRule)
				}
				requireFileState(t, readme, "staged\n")
			} else {
				if len(cards) != 0 {
					t.Fatalf("staged-only git_restore asked %d times: %+v", len(cards), cards)
				}
				requireFileState(t, readme, "dirty\n")
			}
		})
	}
}

// A refused write to a write-floor path is asked once by the exact-path card:
// allowing it lets the second run succeed without another question, and
// declining leaves the file untouched.
func TestRefusedWriteFloorRetryAsksOnceOnExactPath(t *testing.T) {
	confinefixture.RequireRefusalReports(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	home := outsideCommandFolder(t)
	t.Setenv("HOME", home)
	awsDir := filepath.Join(home, ".aws")
	testutil.FailErr(t, "mkdir .aws", os.MkdirAll(awsDir, 0o700))
	creds := filepath.Join(awsDir, "credentials")
	testutil.FailErr(t, "seed credentials", os.WriteFile(creds, []byte("orig\n"), 0o600))

	projectDir := outsideCommandFolder(t)
	cmdLine := fmt.Sprintf("sh -c 'printf updated > \"$1\"' _ '%s'", creds)
	p := newProgramHost(t, gate.PostureBalanced)
	admissiontest.Enable(t)

	// Decline the exact-path card raised by the refused write: nothing is written.
	declinedSession := p.withClientAt(t, projectDir, programModel(map[string]any{"command": cmdLine}), wire.CreateSessionRequest{}, "")
	declinedSession.h.SeedProgress(t, t.Context(), declinedSession.session)
	declinedCards := answerEveryCard(t, declinedSession, true, func() {})
	if len(declinedCards) != 1 || len(declinedCards[0].PathSubjects) != 1 || !declinedCards[0].PathSubjects[0].Exact || declinedCards[0].PathSubjects[0].Path != creds {
		t.Fatalf("declined cards = %+v, want 1 exact-path card for %s", declinedCards, creds)
	}
	requireFileState(t, creds, "orig\n")

	// Allow the exact-path card raised by the refused write: the second run
	// succeeds without another question.
	twoRunModel := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{
			Pattern:      "run the program",
			ToolCalls:    []llm.MockToolCall{{ID: "program-1", Name: "command", Args: map[string]any{"command": cmdLine}}},
			FollowUpText: "First done.",
		},
		{
			Pattern:      "second attempt",
			ToolCalls:    []llm.MockToolCall{{ID: "program-2", Name: "command", Args: map[string]any{"command": cmdLine}}},
			FollowUpText: "Second done.",
		},
	}})
	s := p.withClientAt(t, projectDir, twoRunModel, wire.CreateSessionRequest{}, "")
	s.h.SeedProgress(t, t.Context(), s.session)

	firstCards := answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string {
		return plan.RecommendedOptionID
	}, func() {})
	if len(firstCards) != 1 || len(firstCards[0].PathSubjects) != 1 || !firstCards[0].PathSubjects[0].Exact || firstCards[0].PathSubjects[0].Path != creds {
		t.Fatalf("first run cards = %+v, want 1 exact-path card for %s", firstCards, creds)
	}
	if outcome := s.outcome(t, "program-1"); outcome.Status == 0 {
		t.Fatalf("initial refused write succeeded: %+v", outcome)
	}
	requireFileState(t, creds, "orig\n")

	// Second run in the same session: succeeds with 0 additional cards.
	done := make(chan error, 1)
	go func() {
		_, err := s.h.Sessions.Manager.Submissions.Input(t.Context(), s.session, promptinput.Input{Text: "second attempt"})
		done <- err
	}()
	if err := <-done; err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if outcome := s.outcome(t, "program-2"); outcome.Status != 0 {
		t.Fatalf("second run outcome = %+v, want status 0", outcome)
	}
	requireFileState(t, creds, "updated")
}
