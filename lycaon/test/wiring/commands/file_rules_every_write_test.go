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
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

func shippedRuleID(t *testing.T, pack, slug string) string {
	t.Helper()
	data, err := config.Read(config.DetectionPacksDir.Join(pack, "rules", slug+".yml"))
	testutil.FailErr(t, "read rule "+slug, err)
	var rule struct {
		ID string `yaml:"id"`
	}
	testutil.FailErr(t, "parse rule "+slug, yaml.Unmarshal(data, &rule))
	return rule.ID
}

// protectedFiles returns, for each shipped rule on a written file, the rule's
// id and one file of the home folder its own cases declare.
func protectedFiles(t *testing.T) map[string]string {
	t.Helper()
	const pack = "structured-action-outcomes"
	data, err := config.Read(config.DetectionPacksDir.Join(pack, detectionpack.PackFixturesFile))
	testutil.FailErr(t, "read rule cases", err)
	corpus, err := detectionpack.ParseFixtures(data)
	testutil.FailErr(t, "parse rule cases", err)
	files := map[string]string{}
	for _, row := range corpus.Fixtures {
		for _, positive := range row.Positive {
			if len(positive.WrittenFiles) == 0 {
				continue
			}
			if rel, ok := strings.CutPrefix(positive.WrittenFiles[0], "~/"); ok {
				files[shippedRuleID(t, pack, row.Rule)] = rel
				break
			}
		}
	}
	if len(files) == 0 {
		t.Fatal("no shipped rule protects a file of the home folder")
	}
	return files
}

// answeredCards runs the session's prompt, allows every approval it asks for
// once, and returns the rules those approvals cite.
func answeredCards(t *testing.T, s *commandProgramSession) []hitl.DetectionMatch {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.prompt(t.Context()) }()
	kind := wire.CheckpointKindToolApproval
	var cited []hitl.DetectionMatch
	testutil.WaitFor(t, "the action ends, answering its approvals", func() bool {
		select {
		case err := <-done:
			testutil.FailErr(t, "run the action", err)
			return true
		default:
		}
		pending, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), s.session, &kind)
		if err != nil {
			return false
		}
		for _, checkpoint := range pending {
			plan := checkpoint.ToolApproval.Plan
			if match := plan.Presentation.Detection; match != nil {
				cited = append(cited, hitl.DetectionMatch{PackID: match.PackID, RuleID: match.RuleID})
			}
			_, err := s.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOptionBy(s.h.OwnerCtx(t, t.Context()), s.session, checkpoint.ID,
				onceOptionID(plan), hitl.HumanApproval().WithPathRungs(chosenPathRungs(plan, false)))
			testutil.FailErr(t, "answer approval", err)
		}
		return false
	})
	return cited
}

// No protected file changes before its rule asked, whatever changes it, and
// reading one raises no rule about writing it.
func TestNoProtectedFileChangesBeforeItsRuleAsks(t *testing.T) {
	home := outsideCommandFolder(t)
	t.Setenv("HOME", home)
	files := protectedFiles(t)
	p := newProgramHost(t, gate.PostureBalanced)
	command := func(line string) func([]string) (string, map[string]any) {
		return func(paths []string) (string, map[string]any) {
			lines := make([]string, len(paths))
			for i, path := range paths {
				lines[i] = fmt.Sprintf(line, "'"+path+"'")
			}
			return "command", map[string]any{"command": strings.Join(lines, "\n")}
		}
	}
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
		"edit in place":  {call: command("sed -i 's/alpha/beta/' %s"), writes: true},
		"copy onto":      {call: command("cp notes.txt %s"), writes: true},
		"new file":       {call: command("cp notes.txt %s"), absent: true, writes: true},
		"redirect":       {call: command("echo beta > %s"), writes: true},
		"remove":         {call: command("rm %s"), writes: true},
		"move away":      {call: command("mv %s moved.txt"), writes: true},
		"change mode":    {call: command("chmod 700 %s"), writes: true},
		"read":           {call: command("cat %s")},
		"copy from":      {call: command("cp %s copied.txt")},
		"python write":   {call: python("open(%q, 'w').write('beta\\n')"), writes: true, single: true},
		"python new":     {call: python("open(%q, 'w').write('beta\\n')"), absent: true, writes: true, single: true},
		"python removal": {call: python("os.remove(%q)"), writes: true, single: true},
		"python read":    {call: python("print(open(%q).read())"), single: true},
	} {
		t.Run(name, func(t *testing.T) {
			if action.single {
				requirePythonHTTPRuntime(t, &secretSinkRun{h: p.h})
			}
			testutil.FailErr(t, "seed notes", os.WriteFile(filepath.Join(home, "notes.txt"), []byte("beta\n"), 0o644))
			state := func(path string) string {
				info, err := os.Lstat(path)
				if os.IsNotExist(err) {
					return "absent"
				}
				testutil.FailErr(t, "stat "+path, err)
				body, err := os.ReadFile(path)
				testutil.FailErr(t, "read "+path, err)
				return fmt.Sprintf("%o %q", info.Mode().Perm(), body)
			}
			before := map[string]string{}
			var runs [][]string
			for _, rel := range files {
				path := filepath.Join(home, rel)
				testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
				testutil.FailErr(t, "seed file", os.WriteFile(path, []byte("alpha\n"), 0o644))
				testutil.FailErr(t, "seed mode", os.Chmod(path, 0o644))
				if action.absent {
					testutil.FailErr(t, "remove seed", os.Remove(path))
				}
				before[path] = state(path)
				if action.single || len(runs) == 0 {
					runs = append(runs, nil)
				}
				runs[len(runs)-1] = append(runs[len(runs)-1], path)
			}
			changed := 0
			for _, paths := range runs {
				tool, args := action.call(paths)
				model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
					Pattern: "run the program", ToolCalls: []llm.MockToolCall{{ID: "program-1", Name: tool, Args: args}}, FollowUpText: "Done.",
				}}})
				s := p.withClientAt(t, home, model, wire.CreateSessionRequest{}, "")
				s.h.SeedProgress(t, t.Context(), s.session)
				rules, packs := map[string]bool{}, map[string]bool{}
				for _, match := range answeredCards(t, s) {
					rules[match.RuleID], packs[match.PackID] = true, true
				}
				for id, rel := range files {
					path := filepath.Join(home, rel)
					if before[path] == state(path) {
						if rules[id] && !action.writes {
							t.Errorf("reading %s raised its write rule", rel)
						}
						continue
					}
					before[path] = state(path)
					changed++
					// Key files have a second rule, and one approval cites one of them.
					if !rules[id] && !(packs["key-material"] && strings.HasPrefix(rel, ".ssh/")) {
						t.Errorf("%s changed and its rule did not ask", rel)
					}
				}
			}
			if (changed > 0) != action.writes {
				t.Errorf("%d files changed, writes = %t", changed, action.writes)
			}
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
			cited := answeredCards(t, s)
			if tc.rule == "" {
				if len(cited) != 0 {
					t.Fatalf("a harmless command raised %+v", cited)
				}
				return
			}
			want := shippedRuleID(t, tc.pack, tc.rule)
			for _, match := range cited {
				if match.RuleID == want {
					return
				}
			}
			t.Fatalf("%s did not ask; cited %+v", tc.rule, cited)
		})
	}
}
