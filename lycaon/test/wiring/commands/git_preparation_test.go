package commands

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// hearingModel keeps everything that reaches the model.
type hearingModel struct {
	modelcall.LLMClient
	mu    sync.Mutex
	heard strings.Builder
}

func (m *hearingModel) hear(req modelcall.CompletionRequest) {
	raw, err := json.Marshal(req.Messages)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		raw = []byte("unreadable request: " + err.Error())
	}
	m.heard.Write(raw)
}

func (m *hearingModel) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	m.hear(req)
	return m.LLMClient.Complete(ctx, req)
}

func (m *hearingModel) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	m.hear(req)
	return m.LLMClient.Stream(ctx, req)
}

// filesHolding names the files below root that hold one of texts.
func filesHolding(t *testing.T, root string, texts ...string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err == nil && slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(string(raw), text) }) {
			found = append(found, path)
		}
		return err
	})
	testutil.FailErr(t, "look through "+root, err)
	return found
}

// What a changing Git command prepares before its question tells nothing of a
// file under a rule: neither to the agent, nor to the objects of the repository,
// nor to another command while the question waits. A file that the command leaves
// alone causes no question and no failure.
func TestAGitPreparationKeepsARuledFileToItself(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	p := newProgramHost(t)
	admissiontest.Require(t)
	config, err := configdir.UserConfigDir()
	testutil.FailErr(t, "find the state folder", err)
	workspaces := enginepaths.ActionWorkRootUnder(config)
	const changed, added = "violet-harbor-changed", "violet-harbor-added"
	type outcome struct {
		cards   int
		state   []string
		touched bool
	}
	run := func(t *testing.T, change gitChange, effect string, approve bool) outcome {
		t.Helper()
		rules := ""
		if effect != "" {
			rules = pathRule("private-*", effect)
		}
		model := &hearingModel{LLMClient: programModel(map[string]any{"command": change.command})}
		s := p.withClient(t, model, wire.CreateSessionRequest{}, rules)
		s.h.SeedProgress(t, t.Context(), s.session)
		s.add(t, map[string]string{"private-changed.txt": "committed\n"})
		change.seed(t, s, false)
		s.add(t, map[string]string{"private-changed.txt": "committed\n" + changed + "\n", "private-added.txt": added + "\n"})
		stored := func() bool {
			objects := gittest.Run(t, s.dir, "cat-file", "--batch-all-objects", "--batch")
			return strings.Contains(objects, changed) || strings.Contains(objects, added)
		}
		files := func() []string { return filesHolding(t, s.dir, changed, added) }
		kept := files()
		before, got := change.state(t, s), outcome{}
		c := ruledCall{s, func() error { return s.prompt(t.Context()) }}
		testutil.FailErr(t, "run", <-c.cards(t, func(card wire.CheckpointEvent) bool {
			got.cards++
			if stored() {
				t.Error("before the answer, Git's objects hold the text")
			}
			for _, copied := range filesHolding(t, workspaces, changed, added) {
				for _, reader := range []string{"cat " + copied, "/bin/cat " + copied} {
					other := p.program(t, reader, "")
					c := ruledCall{other, func() error { return other.prompt(t.Context()) }}
					testutil.FailErr(t, "read the copy", <-c.cards(t, func(card wire.CheckpointEvent) bool {
						c.answer(t, card, false)
						return true
					}))
					if text := c.result(t); strings.Contains(text, changed) || strings.Contains(text, added) {
						t.Errorf("another command reads the copy: %s", text)
					}
				}
			}
			c.answer(t, card, approve)
			return true
		}))
		got.state, got.touched = change.state(t, s), stored() || !slices.Equal(files(), kept)
		if left := filesHolding(t, workspaces, changed, added); len(left) > 0 {
			t.Errorf("the copy is still there: %q", left)
		}
		if effect == "" {
			return got
		}
		if !approve && stored() {
			t.Error("without a yes, Git's objects hold the text")
		}
		if model.heard.Len() == 0 {
			t.Fatal("nothing reached the model")
		}
		if heard := model.heard.String(); strings.Contains(heard, changed) || strings.Contains(heard, added) {
			t.Errorf("the agent was told the text: %s", c.result(t))
		}
		if got.cards > 0 || slices.Equal(got.state, before) {
			t.Logf("%q under %s: %d cards, %s", change.command, effect, got.cards, c.result(t))
		}
		return got
	}
	for _, changes := range gitChanges {
		for _, change := range changes {
			t.Run(change.command, func(t *testing.T) {
				free := run(t, change, "", true)
				for _, effect := range []string{"ask", "deny"} {
					// A card about other files gets a yes, so that the command ends.
					ruled := run(t, change, effect, !free.touched)
					switch {
					case !free.touched && (ruled.cards != free.cards || !slices.Equal(ruled.state, free.state)):
						t.Errorf("%s: the command leaves the files alone, and it ends with %d cards and %q, want %d and %q", effect, ruled.cards, ruled.state, free.cards, free.state)
					case free.touched && effect == "ask" && ruled.cards == 0:
						t.Errorf("the command takes up a file under a rule that asks, and nobody was asked")
					case ruled.touched:
						t.Errorf("%s: the command took up a file under the rule", effect)
					}
				}
			})
		}
	}
}

// startedByGit are the settings that name a program for Git to start. Git is
// refused in a repository with one that no option turns off.
func startedByGit(tool string) (refused, ignored [][2]string) {
	refused = [][2]string{
		{"filter.probe.clean", tool + "clean"}, {"filter.probe.smudge", tool + "smudge"}, {"merge.probe.driver", tool + "driver"},
	}
	ignored = [][2]string{
		{"core.hooksPath", filepath.Dir(tool) + "/hooks"}, {"core.fsmonitor", tool + "fsmonitor"}, {"diff.external", tool + "external"},
		{"diff.probe.textconv", tool + "textconv"}, {"diff.probe.command", tool + "command"}, {"credential.helper", tool + "credential"},
		{"core.askPass", tool + "askpass"}, {"core.sshCommand", tool + "ssh"}, {"core.editor", tool + "editor"}, {"sequence.editor", tool + "sequence"},
		{"core.pager", tool + "pager"}, {"core.alternateRefsCommand", tool + "alternates"}, {"interactive.diffFilter", tool + "difffilter"},
		{"gpg.program", tool + "sign"}, {"trailer.probe.command", tool + "trailer"}, {"alias.probe", "!" + tool + "alias"},
	}
	return refused, ignored
}

// gitHooks are the hooks that the changing commands have.
var gitHooks = []string{
	"applypatch-msg", "commit-msg", "post-applypatch", "post-checkout", "post-commit", "post-index-change", "post-merge", "post-rewrite",
	"pre-applypatch", "pre-commit", "pre-merge-commit", "pre-rebase", "prepare-commit-msg", "reference-transaction",
}

// A changing Git command starts no program that the repository or the person's
// own Git settings name, neither in its preparation nor in the change.
func TestAGitPreparationRunsNothingOfTheProject(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	p := newProgramHost(t)
	admissiontest.Require(t)
	bin, err := gitengine.BinaryPath()
	testutil.FailErr(t, "find Git", err)
	personal := filepath.Join(t.TempDir(), "gitconfig")
	// setUp names the programs in the repository and in the person's settings,
	// and returns what has run since.
	setUp := func(t *testing.T, s *commandProgramSession, all bool) (ran func() []string, plain func(args ...string)) {
		t.Helper()
		tools, traces := filepath.Join(s.dir, "tools"), filepath.Join(s.dir, "ran")
		testutil.FailErr(t, "make the folders", os.MkdirAll(filepath.Join(tools, "hooks"), 0o755))
		testutil.FailErr(t, "make the trace folder", os.MkdirAll(traces, 0o755))
		script := func(path string) {
			text := "#!/bin/sh\n: > '" + traces + "/" + filepath.Base(path) + "'\n[ $# -gt 0 ] && [ -f \"$1\" ] && exec cat \"$1\"\nexit 0\n"
			testutil.FailErr(t, "write a program", os.WriteFile(path, []byte(text), 0o755))
		}
		refused, ignored := startedByGit(tools + "/")
		for _, setting := range slices.Concat(refused, ignored) {
			if name := strings.TrimPrefix(setting[1], "!"); setting[0] != "core.hooksPath" {
				script(name)
			}
		}
		for _, hook := range gitHooks {
			script(filepath.Join(tools, "hooks", hook))
			testutil.FailErr(t, "make the hook folder", os.MkdirAll(filepath.Join(s.dir, ".git/hooks"), 0o755))
			script(filepath.Join(s.dir, ".git/hooks", hook))
		}
		testutil.FailErr(t, "leave the programs out", os.MkdirAll(filepath.Join(s.dir, ".git/info"), 0o755))
		testutil.FailErr(t, "leave the programs out", os.WriteFile(filepath.Join(s.dir, ".git/info/exclude"), []byte("/tools/\n/ran/\n"), 0o644))
		plain = func(args ...string) {
			cmd := exec.CommandContext(t.Context(), bin, append([]string{"-C", s.dir, "-c", "user.name=Person", "-c", "user.email=person@example.com"}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+personal)
			out, err := cmd.CombinedOutput()
			t.Logf("git %q: %v %s", args, err, out)
		}
		set := func(file string, settings [][2]string) {
			for _, setting := range settings {
				cmd := exec.CommandContext(t.Context(), bin, "config", "--file", file, setting[0], setting[1])
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("set %s: %v: %s", setting[0], err, out)
				}
			}
		}
		set(personal, slices.Concat(refused, ignored))
		own := ignored
		if all {
			own = slices.Concat(refused, ignored)
		}
		set(filepath.Join(s.dir, ".git/config"), own)
		return func() []string {
			entries, err := os.ReadDir(traces)
			testutil.FailErr(t, "read the traces", err)
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			return names
		}, plain
	}
	seed := func(t *testing.T, change gitChange) *commandProgramSession {
		t.Helper()
		s := p.program(t, change.command, pathRule("held.txt", "ask"))
		s.add(t, map[string]string{".gitattributes": "*.txt filter=probe diff=probe merge=probe\n"})
		change.seed(t, s, false)
		return s
	}

	t.Run("plain Git starts them", func(t *testing.T) {
		s := seed(t, gitChange{})
		ran, plain := setUp(t, s, true)
		s.add(t, map[string]string{"held.txt": "edited here\n"})
		plain("update-index", "--fsmonitor")
		plain("status")
		plain("diff")
		plain("add", "held.txt")
		plain("commit", "-S", "-m", "signed")
		plain("commit", "--allow-empty")
		plain("commit", "--no-edit", "-m", "ours")
		plain("merge", "theirs")
		plain("probe")
		for _, want := range []string{"clean", "smudge", "driver", "fsmonitor", "command", "editor", "sign", "alias", "pre-commit", "post-index-change"} {
			if !slices.Contains(ran(), want) {
				t.Errorf("%s left no trace, so its absence proves nothing; seen %q", want, ran())
			}
		}
	})
	t.Setenv("GIT_CONFIG_GLOBAL", personal)
	for _, changes := range gitChanges {
		for _, change := range changes {
			for _, all := range []bool{true, false} {
				name := change.command + ", with programs Git can leave out"
				if all {
					name = change.command + ", with every program"
				}
				t.Run(name, func(t *testing.T) {
					s := seed(t, change)
					before, config := change.state(t, s), filepath.Join(s.dir, ".git/config")
					own, err := os.ReadFile(config)
					testutil.FailErr(t, "keep the settings", err)
					ran, _ := setUp(t, s, all)
					c := ruledCall{s, func() error { return s.prompt(t.Context()) }}
					testutil.FailErr(t, "run", <-c.cards(t, func(card wire.CheckpointEvent) bool {
						c.answer(t, card, true)
						return true
					}))
					if names := ran(); len(names) > 0 {
						t.Errorf("started %q", names)
					}
					testutil.FailErr(t, "put the settings back", os.WriteFile(config, own, 0o644))
					testutil.FailErr(t, "remove the programs", os.RemoveAll(filepath.Join(s.dir, "tools")))
					testutil.FailErr(t, "remove the traces", os.RemoveAll(filepath.Join(s.dir, "ran")))
					if !all && slices.Equal(change.state(t, s), before) {
						t.Errorf("the command changed nothing, so it proves nothing: %s", c.result(t))
					}
				})
			}
		}
	}
}
