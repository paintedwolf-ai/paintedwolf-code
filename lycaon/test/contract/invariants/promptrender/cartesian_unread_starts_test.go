package promptrender_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// unreadStarts are the ways in which the words of a program do not name a command
// that it starts, each with the program that starts it.
var unreadStarts = map[string]struct {
	argv    []string
	program string
}{
	"arguments":            {[]string{"bash", "-c", `"$@"`, "_", "rg", "x"}, "bash"},
	"variable":             {[]string{"/bin/sh", "-c", "$X y"}, "sh"},
	"evaluated text":       {[]string{"zsh", "-c", `eval "$X"`}, "eval"},
	"file pattern":         {[]string{"bash", "-c", "/bin/r? x"}, "bash"},
	"unfinished script":    {[]string{"bash", "-c", "if"}, "bash"},
	"through another":      {[]string{"env", "bash", "-c", `"$X"`}, "bash"},
	"encoded script":       {[]string{"pwsh", "-EncodedCommand", "x"}, "pwsh"},
	"script from input":    {[]string{"pwsh", "-Command", "-"}, "pwsh"},
	"more than it follows": {append(slices.Repeat([]string{"env"}, 12), "rg", "x"), "env"},
}

type fixedRuleLayers settings.ApprovalRuleLayers

func (l fixedRuleLayers) RuleLayers(context.Context, string) settings.ApprovalRuleLayers {
	return settings.ApprovalRuleLayers(l)
}

// A start that nobody can read asks for each way it can be unread and each rule
// that may be about it. The card names the program and whose rule it is, and no
// card asks where nobody has a rule on a command.
func TestUnreadStartCardsAcrossWaysAndRules(t *testing.T) {
	stakes := map[string]string{} // layers -> what the card says is at stake
	for way, start := range unreadStarts {
		for _, person := range []bool{false, true} {
			for _, project := range []bool{false, true} {
				for _, rule := range []settings.ApprovalRule{
					{Category: settings.ApprovalCategoryTool, Pattern: "git push", Effect: settings.ApprovalEffectAsk},
					{Category: settings.ApprovalCategoryCommand, Pattern: "npm publish*", Effect: settings.ApprovalEffectDeny},
				} {
					layers := fmt.Sprintf("person=%t project=%t", person, project)
					label := fmt.Sprintf("%s, %s, %s rule on a %s", way, layers, rule.Effect, rule.Category)
					var rules fixedRuleLayers
					if person {
						rules.Device = []settings.ApprovalRule{rule}
					}
					if project {
						rules.Project = []settings.ApprovalRule{rule}
					}
					store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
					contractcheck.FailErr(t, "create the approval store", err)
					sources := settingstest.EmptySources()
					sources.ApprovalRules = rules
					result, err := settings.NewRuleApprovalGate(store, sources).Evaluate(t.Context(), hitl.ProposedAction{
						Invocation: hitl.ActionInvocation{
							Tool: "command", NativeCommand: toolcontract.ExternalLaunchForm(), ActionEntry: hitl.ActionEntry{EntryTool: "command"},
							BoundStages: []toolcontract.ExecutionStage{{Argv: start.argv, CommandLine: strings.Join(start.argv, " ")}},
						},
						Execution: hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}},
					})
					contractcheck.FailErr(t, "evaluate "+label, err)
					asks := result.Decision != nil && slices.Contains(result.Decision.Gates(), api.GateUnreadCommand)
					if asks != (person || project) || result.Denied {
						t.Errorf("%s: asks %t, denied %t", label, asks, result.Denied)
						continue
					}
					if !asks {
						continue
					}
					if result.Decision.Primary != api.GateUnreadCommand {
						t.Errorf("%s: the card is about %s", label, result.Decision.Primary)
						continue
					}
					card := toolapproval.ExplainGate(toolapproval.ApprovalExplanation{What: "Run a command"}, result.Decision)
					if !strings.Contains(card.What, " "+start.program+" ") {
						t.Errorf("%s: the card does not name %s: %q", label, start.program, card.What)
					}
					if said, ok := stakes[layers]; ok && said != card.IfWrong {
						t.Errorf("%s: the card says %q, and %q for the same rules", label, card.IfWrong, said)
					}
					stakes[layers] = card.IfWrong
				}
			}
		}
	}
	said := map[string]string{}
	for layers, text := range stakes {
		if other, ok := said[text]; ok {
			t.Errorf("the card does not tell %s from %s: %q", layers, other, text)
		}
		said[text] = layers
	}
}
