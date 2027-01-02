package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// gitChange is a Git command that can change held.txt without being told its
// path, or that works out its result before it changes anything.
type gitChange struct {
	command string
	// from is the branch that is checked out, and edited whether held.txt then
	// has text that is not committed.
	from   string
	edited bool
	// before runs Git in the project first.
	before []string
	// fileOnly marks a form that takes no link.
	fileOnly bool
}

// gitChanges are forms of every Git command of the catalog that changes the
// files of a repository. The branch theirs changes held.txt, and aside does not.
var gitChanges = map[string][]gitChange{
	"git restore":     {{command: "git restore held.txt", edited: true}, {command: "git restore .", edited: true}, {command: "git restore --source theirs .", edited: true}},
	"git checkout":    {{command: "git checkout -- held.txt", edited: true}, {command: "git checkout theirs"}},
	"git switch":      {{command: "git switch theirs"}, {command: "git switch aside"}},
	"git merge":       {{command: "git merge theirs"}, {command: "git merge aside"}},
	"git pull":        {{command: "git pull . theirs"}},
	"git cherry-pick": {{command: "git cherry-pick theirs"}},
	"git revert":      {{command: "git revert --no-edit HEAD"}},
	"git rebase":      {{command: "git rebase theirs", from: "aside"}},
	"git reset":       {{command: "git reset --hard theirs"}},
	"git stash":       {{command: "git stash push", edited: true}, {command: "git stash pop", edited: true, before: []string{"stash"}}},
	"git apply":       {{command: "git apply theirs.patch", fileOnly: true}},
	"git rm":          {{command: "git rm held.txt"}},
	"git mv":          {{command: "git mv held.txt moved.txt"}},
	"git add":         {{command: "git add .", edited: true}},
	"git commit": {{command: "git commit -a -m change", edited: true}, {command: "git commit -m change -- held.txt", edited: true},
		{command: "git add held.txt && git commit -m change", edited: true}},
	"git bisect": {{command: "git bisect start theirs main~1", from: "theirs"}},
}

// gitRefChanges change branches, tags or a remote, and no file.
var gitRefChanges = []string{"git branch", "git tag", "git fetch", "git push"}

// seed makes the repository that the command changes.
func (change gitChange) seed(t *testing.T, s *commandProgramSession, link bool) {
	t.Helper()
	git := func(args ...string) string { return gittest.Run(t, s.dir, args...) }
	put := func(version string) {
		path := filepath.Join(s.dir, "held.txt")
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if link {
			s.link(t, map[string]string{"held.txt": version + ".txt"})
		} else {
			s.add(t, map[string]string{"held.txt": version + "\n"})
		}
	}
	s.add(t, map[string]string{"beside.txt": "first\n"})
	if link {
		for _, version := range []string{"first", "second", "theirs", "edited here"} {
			s.add(t, map[string]string{version + ".txt": version + "\n"})
		}
	}
	put("first")
	gittest.InitCommit(t, s.dir, "first")
	git("branch", "-M", "main")
	put("second")
	gittest.CommitAll(t, s.dir, "second")
	git("checkout", "-q", "-b", "aside")
	s.add(t, map[string]string{"beside.txt": "aside\n"})
	gittest.CommitAll(t, s.dir, "aside")
	git("checkout", "-q", "-b", "theirs", "main")
	put("theirs")
	gittest.CommitAll(t, s.dir, "theirs")
	git("checkout", "-q", "main")
	s.add(t, map[string]string{"theirs.patch": git("diff", "main", "theirs")})
	if change.from != "" {
		git("checkout", "-q", change.from)
	}
	if change.edited {
		// Its length tells it from the committed text. Git compares no more when
		// both were written in one second and the index is newer.
		put("edited here")
	}
	if change.before != nil {
		git(change.before...)
	}
	// Git reads a file again that is not older than the index.
	later := time.Now().Add(time.Hour)
	testutil.FailErr(t, "set the index apart", os.Chtimes(filepath.Join(s.dir, ".git", "index"), later, later))
}

// state is everything of the repository that the command can change, without the
// rules that the project keeps.
func (change gitChange) state(t *testing.T, s *commandProgramSession) []string {
	t.Helper()
	git := func(args ...string) string { return gittest.Run(t, s.dir, args...) }
	target, _ := os.Readlink(filepath.Join(s.dir, "held.txt"))
	return append(s.entries(t), target, git("status", "--porcelain"), git("ls-tree", "HEAD", "--", "beside.txt", "held.txt", "moved.txt"), git("branch", "--show-current"), git("stash", "list"))
}

// A path rule holds for a file in the same way whether it names the file alone
// or its place in the project, and an approved command ends as it does without a
// rule. So nothing that Git prepares before the question can fail on the rule.
func TestAGitCommandAsksTheSameHoweverARuleNamesTheFile(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	p := newProgramHost(t)
	admissiontest.Require(t)
	type outcome struct {
		cards int
		state []string
	}
	run := func(t *testing.T, change gitChange, link bool, rule string, approve bool) outcome {
		t.Helper()
		s := p.program(t, change.command, rule)
		change.seed(t, s, link)
		state := func() []string {
			return change.state(t, s)
		}
		before, got := state(), outcome{}
		c := ruledCall{s, func() error { return s.prompt(t.Context()) }}
		testutil.FailErr(t, "run", <-c.cards(t, func(card wire.CheckpointEvent) bool {
			raw, err := json.Marshal(card.ToolApproval)
			testutil.FailErr(t, "encode the card", err)
			if rule != "" && !strings.Contains(string(raw), "held.txt") {
				t.Errorf("the card does not name the file: %s", raw)
			}
			if now := state(); !slices.Equal(now, before) {
				t.Errorf("before the answer: %q, want %q", now, before)
			}
			got.cards++
			c.answer(t, card, approve)
			return true
		}))
		got.state = state()
		if !approve && got.cards > 0 && !slices.Equal(got.state, before) {
			t.Errorf("declined, and it ends with %q, want %q", got.state, before)
		}
		t.Logf("%q with rule %q, approved %t: %d cards", change.command, rule, approve, got.cards)
		if rule == "" && slices.Equal(got.state, before) {
			t.Fatalf("without a rule it changes nothing: %s", c.result(t))
		}
		if t.Failed() || approve && rule != "" {
			t.Logf("result: %s", c.result(t))
		}
		return got
	}
	for _, changes := range gitChanges {
		for i, change := range changes {
			for _, link := range []bool{false, true} {
				if link && (i > 0 || change.fileOnly) {
					continue
				}
				name := change.command
				if link {
					name += " of a link"
				}
				t.Run(name, func(t *testing.T) {
					free := run(t, change, link, "", true)
					placed := run(t, change, link, pathRule("./held.txt", "ask"), true)
					named := run(t, change, link, pathRule("held.txt", "ask"), true)
					if named.cards > 1 {
						t.Errorf("%d questions for one act", named.cards)
					}
					if placed.cards != named.cards || !slices.Equal(placed.state, named.state) {
						t.Errorf("the rule on the place gave %+v, on the name %+v", placed, named)
					}
					if !slices.Equal(named.state, free.state) {
						t.Errorf("approved, and it ends with %q, want %q", named.state, free.state)
					}
					if declined := run(t, change, link, pathRule("held.txt", "ask"), false); declined.cards > named.cards {
						t.Errorf("declined after %d cards, approved with %d", declined.cards, named.cards)
					}
				})
			}
		}
	}
}

// Every Git command of the catalog that changes files has forms above or among
// the calls that name a covered file.
func TestGitChangesCoverTheCommandCatalog(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	for _, spec := range catalog.Commands {
		writes := slices.ContainsFunc(spec.Effects, func(e toolcontract.EffectRequirement) bool { return slices.Contains(e.Requires, "write") })
		name := strings.Join(strings.Fields(spec.Name)[:min(2, len(strings.Fields(spec.Name)))], " ")
		if writes && strings.HasPrefix(name, "git ") && !slices.Contains(gitRefChanges, name) && len(gitChanges[name]) == 0 && len(changingCalls[name]) == 0 {
			t.Errorf("%s has no form: %s", spec.Name, spec.Argv)
		}
	}
}
