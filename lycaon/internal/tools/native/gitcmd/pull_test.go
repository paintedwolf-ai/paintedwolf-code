package gitcmd

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// pullSituation is a checkout and what is asked of it. Its remote holds main,
// ahead by a commit, and a branch that sorts before it and must never arrive
// unasked.
type pullSituation struct {
	name     string
	prepare  func(h *harness, origin string)
	operands []string
	// reason is the refusal when the fetch marks nothing a pull may take.
	reason string
	// octopus marks the one form Git merges and the host refuses.
	octopus bool
}

func pullSituations() []pullSituation {
	none := func(*harness, string) {}
	diverge := func(h *harness, _ string) {
		h.write("mine.txt", "mine\n")
		h.git("add", "mine.txt")
		h.git("commit", "-q", "-m", "mine")
	}
	return []pullSituation{
		{name: "behind its upstream", prepare: none},
		{name: "diverged from its upstream", prepare: diverge},
		{name: "level with its upstream", prepare: func(h *harness, _ string) {
			h.git("fetch", "-q", "origin")
			h.git("reset", "-q", "--hard", "origin/main")
		}},
		{name: "ahead of its upstream", prepare: func(h *harness, origin string) {
			h.git("fetch", "-q", "origin")
			h.git("reset", "-q", "--hard", "origin/main")
			diverge(h, origin)
		}},
		{name: "a named branch", prepare: none, operands: []string{"origin", "another"}},
		{name: "a named tag", prepare: none, operands: []string{"origin", "v9"}},
		{name: "a refspec with a destination", prepare: none, operands: []string{"origin", "another:copied"}},
		{name: "a named branch while detached", prepare: func(h *harness, _ string) { h.git("checkout", "-q", "--detach") }, operands: []string{"origin", "main"}},
		{name: "the upstream's remote without a branch", prepare: none, operands: []string{"origin"}},
		{name: "no upstream", prepare: func(h *harness, _ string) { h.git("checkout", "-q", "-b", "fresh") }, reason: git.PullWithoutUpstream},
		{name: "a remote without a branch and no upstream", prepare: func(h *harness, _ string) { h.git("checkout", "-q", "-b", "fresh") }, operands: []string{"origin"}, reason: git.PullRemoteWithoutRef},
		{name: "another remote without a branch", prepare: func(h *harness, origin string) { h.git("remote", "add", "mirror", origin) }, operands: []string{"mirror"}, reason: git.PullRemoteWithoutRef},
		{name: "detached", prepare: func(h *harness, _ string) { h.git("checkout", "-q", "--detach") }, reason: git.PullDetachedHead},
		{name: "an upstream deleted on the remote", prepare: func(h *harness, _ string) {
			h.git("config", "branch.main.merge", "refs/heads/deleted")
		}, reason: git.PullUpstreamMissing},
		{name: "several upstreams", prepare: func(h *harness, _ string) {
			h.git("config", "--add", "branch.main.merge", "refs/heads/another")
		}, reason: git.PullSeveralBranches, octopus: true},
		{name: "a named branch the remote lacks", prepare: none, operands: []string{"origin", "absent"}},
	}
}

// pullFlags are the ways to join a caller can name; Den names all but the
// last by its request.
var pullFlags = []struct {
	flag string
	join git.PullJoin
	den  bool
}{
	{"", git.PullBySettings, true},
	{"--no-rebase", git.PullByMerge, true},
	{"--rebase", git.PullByRebase, true},
	{"--ff-only", git.PullBySettings, false},
}

// pullSettings are the settings Git's own pull reads; the first is none.
var pullSettings = [][][2]string{
	nil,
	{{"pull.rebase", "true"}},
	{{"pull.rebase", "false"}},
	{{"pull.rebase", "false"}, {"branch.main.rebase", "true"}},
	{{"pull.rebase", "true"}, {"branch.main.rebase", "no"}},
	{{"pull.ff", "only"}},
	{{"pull.ff", "only"}, {"pull.rebase", "true"}},
	{{"pull.ff", "false"}},
	{{"pull.ff", "true"}},
	{{"merge.ff", "false"}},
	{{"merge.ff", "only"}},
}

// Whoever pulls takes what Git's own pull takes in the same checkout, and
// changes nothing where Git changes nothing.
func TestEveryPullTakesWhatGitsOwnPullTakes(t *testing.T) {
	t.Parallel()
	for i, situation := range pullSituations() {
		settings := pullSettings[:1]
		// The first situations differ in which side has commits.
		if i < 4 {
			settings = pullSettings
		}
		for _, configured := range settings {
			t.Run(fmt.Sprint(situation.name, configured), func(t *testing.T) {
				t.Parallel()
				seed, origin := pullFixture(t)
				situation.prepare(seed, origin)
				for _, setting := range configured {
					seed.git("config", setting[0], setting[1])
				}
				for _, asked := range pullFlags {
					comparePull(t, seed, origin, situation, asked.flag, asked.join, asked.den)
				}
			})
		}
	}
}

func comparePull(t *testing.T, seed *harness, origin string, situation pullSituation, flag string, join git.PullJoin, asDen bool) {
	t.Helper()
	before := pullState(seed)
	reference := copyHarness(t, seed)
	args := []string{"pull", "-q"}
	if flag != "" {
		args = append(args, flag)
	}
	args = append(args, situation.operands...)
	_, _, status := reference.direct(reference.root, args...)
	taken := status == 0 && (!situation.octopus || flag == "--ff-only" || flag == "--rebase")
	if situation.reason != "" && taken {
		t.Fatalf("git %v succeeded; the situation is not the one it names", args)
	}
	want := pullState(reference)
	if !taken {
		want = before
	}

	agent := copyHarness(t, seed)
	agent.approveLocalPaths(false, origin)
	result := agent.exec(append([]string{"git"}, args...)...)
	checkPull(t, "agent "+flag, agent, result.err == nil && result.result.Status == 0, taken, before, want)
	if situation.reason != "" {
		reject := toolrejection.AsToolReject(result.err)
		if reject == nil || reject.Data["reason"] != situation.reason {
			t.Fatalf("agent %s: want the refusal %s, got %v", flag, situation.reason, result.err)
		}
		if command, _ := reject.Data["git_pull_command"].(string); flag != "--no-rebase" && !strings.HasSuffix(command, flag) {
			t.Fatalf("agent %s is told to run %q", flag, command)
		}
	}
	if !asDen {
		return
	}
	den := copyHarness(t, seed)
	request := git.PullRequest{Join: join}
	if len(situation.operands) > 0 {
		request.Remote = situation.operands[0]
	}
	if len(situation.operands) > 1 {
		request.Ref = situation.operands[1]
	}
	err := git.NewManager().PullRef(t.Context(), den.root, request)
	checkPull(t, "Den "+flag, den, err == nil, taken, before, want)
	if situation.reason != "" && !strings.Contains(errorText(err), situation.reason) {
		t.Fatalf("Den %s: want the refusal %s, got %v", flag, situation.reason, err)
	}
}

// Diverged sides that nothing decides, or whose setting a pull cannot follow
// here, are answered with both sides and the commands that decide.
func TestADivergedPullNamesBothWaysToJoin(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		setting string
		words   []string
		branch  string
	}{
		"no setting":          {words: []string{"git", "pull"}, branch: "main"},
		"interactive setting": {setting: "interactive", words: []string{"git", "pull", "origin", "another"}, branch: "another"},
		"merges setting":      {setting: "merges", words: []string{"git", "pull", "-q"}, branch: "main"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, origin := pullFixture(t)
			h.write("mine.txt", "mine\n")
			h.git("add", "mine.txt")
			h.git("commit", "-q", "-m", "mine")
			if c.setting != "" {
				h.git("config", "pull.rebase", c.setting)
			}
			before := pullState(h)
			h.approveLocalPaths(false, origin)
			result := h.exec(c.words...)
			result.refused(t, name, "GIT_PULL_DIVERGED")
			data := toolrejection.AsToolReject(result.err).Data
			rest := strings.Join(c.words[2:], " ")
			want := map[string]any{
				"git_pull_branch": "main", "git_pull_remote": "origin", "git_pull_remote_branch": c.branch,
				"git_pull_ahead": 1, "git_pull_behind": 1, "git_pull_setting": "",
				"git_pull_merge_command":  strings.TrimSpace("git pull --no-rebase " + rest),
				"git_pull_rebase_command": strings.TrimSpace("git pull --rebase " + rest),
			}
			if c.setting != "" {
				want["git_pull_setting"] = "pull.rebase=" + c.setting
			}
			if !maps.Equal(data, want) {
				t.Fatalf("facts %v, want %v", data, want)
			}
			if after := pullState(h); after != before {
				t.Fatalf("the refused pull changed the checkout:\n%s\nwant\n%s", after, before)
			}
			for _, key := range []string{"git_pull_merge_command", "git_pull_rebase_command"} {
				offered := copyHarness(t, h)
				offered.approveLocalPaths(false, origin)
				if done := offered.exec(strings.Fields(want[key].(string))...); done.err != nil || done.result.Status != 0 {
					t.Fatalf("%s: %+v, %v", want[key], done.result, done.err)
				}
			}
		})
	}
}

func checkPull(t *testing.T, who string, h *harness, succeeded, taken bool, before, want string) {
	t.Helper()
	got := pullState(h)
	if succeeded != taken || got != want {
		t.Fatalf("%s: succeeded=%t, want %t\nstate %s\nwant  %s", who, succeeded, taken, got, want)
	}
	if subject := h.git("reflog", "-1", "--format=%gs"); taken && got != before && !strings.HasPrefix(subject, "pull") {
		t.Fatalf("%s: the move is recorded as %q, not as a pull", who, subject)
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// pullState is the checkout without what only the time or the message of a
// new commit decides.
func pullState(h *harness) string {
	h.t.Helper()
	return strings.Join([]string{
		h.git("rev-parse", "--abbrev-ref", "HEAD"), h.git("log", "--format=%T"),
		h.git("log", "--first-parent", "--format=%T"), h.git("status", "--porcelain"),
	}, "\n")
}

func pullFixture(t *testing.T) (*harness, string) {
	t.Helper()
	h := newHarness(t)
	h.clean()
	origin := h.bareRemote(t, "origin.git")
	h.git("remote", "add", "origin", origin)
	h.git("push", "-q", "-u", "origin", "main")
	other := filepath.Join(t.TempDir(), "other")
	run := func(dir string, args ...string) {
		t.Helper()
		if out, stderr, status := h.direct(dir, args...); status != 0 {
			t.Fatalf("git %v: %d %s %s", args, status, out, stderr)
		}
	}
	run(h.root, "clone", "-q", origin, other)
	author := h.withT(t)
	author.root = other
	commit := func(name string) {
		author.write(name, name+"\n")
		run(other, "add", name)
		run(other, "commit", "-q", "-m", name)
	}
	run(other, "checkout", "-q", "-b", "another")
	commit("another.txt")
	run(other, "tag", "-a", "-m", "nine", "v9")
	run(other, "checkout", "-q", "main")
	commit("ahead.txt")
	run(other, "push", "-q", "origin", "main", "another", "v9")
	return h, origin
}

func copyHarness(t *testing.T, seed *harness) *harness {
	t.Helper()
	h := newUninitializedHarness(t)
	cloneTree(t, seed.root, h.root)
	return h
}
