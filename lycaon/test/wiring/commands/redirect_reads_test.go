//go:build darwin || linux

package commands

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// readingCommands name their file last and read the same content from a
// redirect. The first one meets every combination, the others the places and files.
var readingCommands = []string{
	"tail -n 1", "cat", "head -n 1", "nl", "wc -l", "sort", "uniq", "cut -c 1", "tac", "rev", "od -c", "base64",
	"grep -c alpha", "sed -n 1p", "awk 1", "sha256sum", "md5sum",
}

// redirectCase is one way to come to a file.
type redirectCase struct {
	command, file, answer, rule string
	outside                     bool
}

// cards counts the approvals of reading the file with the command, given the
// answers before it.
func (c redirectCase) cards(t *testing.T, p *programHost, redirect bool) (int, []string) {
	t.Helper()
	folder := "sub"
	if c.outside {
		folder = outsideCommandFolder(t)
		seedSensitive(t, folder)
	}
	reading := c.command + " FILE"
	if redirect {
		reading = c.command + " < FILE"
	}
	commands := []string{reading}
	switch c.answer {
	case "once":
		commands = []string{"head -n 1 FILE; " + reading}
	case "for this chat":
		commands = []string{"ls DIR", reading}
	}
	s := programCallsUnder(t, p, strings.NewReplacer("FILE", filepath.Join(folder, c.file), "DIR", folder), commands, c.rule)
	if !c.outside {
		seedSensitive(t, s.dir)
	}
	plans := answerCards(t, s, func(n int, plan wire.ApprovalPlan) string {
		if c.answer == "for this chat" && n == 1 {
			return plan.RecommendedOptionID
		}
		return onceOptionID(plan)
	}, func() {})
	last := "program-1"
	if c.answer == "for this chat" {
		last = "program-2"
	}
	if outcome := s.outcome(t, last); outcome.State != "completed" || outcome.Status != 0 || outcome.Refusal != nil {
		t.Errorf("%s did not run after its answers: %+v %+v", reading, outcome, outcome.Refusal)
	}
	return len(plans), asked(plans)
}

// A file behind "<" is read by the command it stands at, so it asks what the
// same file asks as an argument, whatever was answered before.
func TestARedirectAsksWhatTheCommandAsksForTheFile(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	rules := map[string]string{
		"no rule": "", "a rule on command": "  - category: tool\n    pattern: command\n    effect: ask\n",
		"a rule on read": tailToolRule, "a rule on tail": tailCommandRule,
	}
	compare := func(name string, c redirectCase) {
		t.Run(name, func(t *testing.T) {
			named, forNamed := c.cards(t, p, false)
			redirected, forRedirected := c.cards(t, p, true)
			if named != redirected {
				t.Errorf("%d approvals by name and %d by redirect:\n%v\n%v", named, redirected, forNamed, forRedirected)
			}
			if special := c.file == ".env"; special && named == 0 || !special && c.rule == "" && c.outside == (named == 0) {
				t.Errorf("%d approvals for %s", named, c.file)
			}
		})
	}
	for _, outside := range []bool{false, true} {
		for _, file := range []string{"a.txt", ".env"} {
			place := map[bool]string{false: "project", true: "outside"}[outside] + "/" + file
			if !outside && file == "a.txt" {
				file = "b.txt"
			}
			for rule, body := range rules {
				for _, answer := range []string{"no answer", "once", "for this chat"} {
					compare(strings.Join([]string{readingCommands[0], place, rule, answer}, "/"), redirectCase{readingCommands[0], file, answer, body, outside})
				}
			}
			for _, command := range readingCommands[1:] {
				compare(command+"/"+place, redirectCase{command, file, "once", "", outside})
			}
		}
	}
}

// A rule on the tool is answered once for the program, wherever a redirect stands.
func TestARuleOnAToolIsAnsweredOnceForItsRedirects(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	for _, tool := range []string{"command", "read"} {
		for _, command := range []string{
			"tail -n 1 < sub/b.txt",
			"for i in 1 2 3; do tail -n 1 < sub/b.txt; done",
			"tail -n 1 sub/b.txt; { cat; } < sub/b.txt",
			"tail -n 1 sub/b.txt; while read -r line; do echo x; done < sub/b.txt",
		} {
			t.Run(tool+"/"+command, func(t *testing.T) {
				s := programCallsUnder(t, p, strings.NewReplacer(), []string{command}, "  - category: tool\n    pattern: "+tool+"\n    effect: ask\n")
				seedSensitive(t, s.dir)
				if plans := allowEveryCard(t, s); len(plans) != 1 {
					t.Errorf("%d approvals, want 1: %v", len(plans), asked(plans))
				}
			})
		}
	}
}

// What a card showed a command doing to a file opens nothing else about it to
// another command. The rule makes the first one ask in every case.
func TestAnAnswerGivesAnotherCommandOnlyWhatItsCardNamed(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	kinds := []string{"read", "names", "mode", "write"}
	actions := map[string]string{
		"read": "cat FILE", "names": "ls -l FILE", "mode": "chmod 600 FILE", "write": "sed -i s/alpha/beta/ FILE",
	}
	for _, file := range []string{".env", "a.txt"} {
		for _, first := range kinds {
			for _, second := range kinds {
				if first == second {
					continue
				}
				t.Run(strings.Join([]string{file, first, second}, "/"), func(t *testing.T) {
					cards := func(commands ...string) ([]wire.ApprovalPlan, []string) {
						folder := outsideCommandFolder(t)
						seedSensitive(t, folder)
						word, _, _ := strings.Cut(actions[first], " ")
						s := programCallsUnder(t, p, strings.NewReplacer("FILE", filepath.Join(folder, file)), commands,
							"  - category: command\n    pattern: \""+word+" *\"\n    effect: ask\n")
						plans := allowEveryCard(t, s)
						if outcome := s.outcome(t, "program-1"); outcome.StopCode != "" || outcome.Refusal != nil {
							t.Errorf("%s did not run after its answers: %+v %+v", commands, outcome, outcome.Refusal)
						}
						return plans, asked(plans)
					}
					alone, _ := cards(actions[second])
					before, _ := cards(actions[first])
					both, list := cards(actions[first] + "; " + actions[second])
					want := len(before) + len(alone)
					if len(both) != want {
						t.Errorf("%d approvals, want %d: %v", len(both), want, list)
					}
				})
			}
		}
	}
}
