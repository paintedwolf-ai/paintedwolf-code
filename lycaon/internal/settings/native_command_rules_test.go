package settings_test

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNativeCommandRulesFollowReachedArgv(t *testing.T) {
	for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectAsk, settings.ApprovalEffectDeny} {
		t.Run(string(effect), func(t *testing.T) {
			stageBundledApprovals(t, []settings.ApprovalRule{{
				Category: settings.ApprovalCategoryCommand, Pattern: "sort -o*", Effect: effect,
			}})
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			approval := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: "sort", Args: map[string]any{"command": "echo harmless"},
				BoundStages: []toolcontract.ExecutionStage{{
					Argv: []string{"sort", "-o", "sorted.txt", "data.txt"}, Pipeline: toolcontract.PipelinePosition{Before: "echo harmless"},
				}},
			}}
			result, err := approval.Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate native rule", err)
			if result.Denied != (effect == settings.ApprovalEffectDeny) || !result.Denied && !result.Required() {
				t.Fatalf("native %s rule was missed: %+v", effect, result)
			}
			if len(result.MatchedRules) != 1 || result.MatchedRules[0].Command != "sort -o sorted.txt data.txt" {
				t.Fatalf("native rule citation = %+v", result.MatchedRules)
			}
			action.Invocation.BoundStages[0].Argv = []string{"sort", "data.txt"}
			action.Invocation.BoundStages[0].Pipeline.Before = "sort -o sorted.txt data.txt"
			action.Invocation.Args["command"] = "sort -o sorted.txt data.txt"
			result, err = approval.Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate unmatched argv", err)
			if len(result.MatchedRules) != 0 {
				t.Fatalf("display or arguments supplied command authority: %+v", result.MatchedRules)
			}
		})
	}
}

// A rule on a command holds for the installed program of that name too, for
// every command of the catalog and under every name the command answers to.
func TestToolRulesHoldForTheInstalledProgram(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load the command catalog", err)
	for _, spec := range catalog.Commands {
		if toolcontract.IsExternalLaunchForm(spec.Name) {
			continue
		}
		tool, err := commandprogram.StageTool(spec.Name)
		testutil.FailErr(t, "stage tool of "+spec.Name, err)
		tool = cmp.Or(tool, spec.Name)
		words := strings.Fields(spec.Name)
		installed := hitl.ActionInvocation{Tool: "command", NativeCommand: toolcontract.ExternalLaunchForm(), ActionEntry: hitl.ActionEntry{EntryTool: "command"}}
		installed.BoundStages = []toolcontract.ExecutionStage{{Argv: append([]string{"/opt/tools/" + words[0]}, words[1:]...)}}
		for _, pattern := range []string{spec.Name, tool} {
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			testutil.FailErr(t, "save the rule", store.PutGlobal(settings.ApprovalConfig{Rules: []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: pattern, Effect: settings.ApprovalEffectDeny}}}))
			approval := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			for form, invocation := range map[string]hitl.ActionInvocation{
				"native": {Tool: tool, NativeCommand: spec.Name, ActionEntry: hitl.ActionEntry{EntryTool: "command"}}, "installed": installed,
			} {
				result, err := approval.Evaluate(t.Context(), hitl.ProposedAction{Invocation: invocation})
				testutil.FailErr(t, "evaluate "+spec.Name, err)
				if !result.Denied {
					t.Errorf("a rule on %s missed the %s %s", pattern, form, spec.Name)
				}
			}
		}
	}
}

// installedProgramDenied reports whether a deny rule on tool stops an installed
// program run with argv.
func installedProgramDenied(t *testing.T, tool string, argv ...string) bool {
	t.Helper()
	return installedProgramAnswer(t, settings.ApprovalRule{Category: settings.ApprovalCategoryTool, Pattern: tool, Effect: settings.ApprovalEffectDeny}, argv).Denied
}

func installedProgramAnswer(t *testing.T, rule settings.ApprovalRule, argv []string) *hitl.ApprovalResult {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create approval store", err)
	testutil.FailErr(t, "save the rule", store.PutGlobal(settings.ApprovalConfig{Rules: []settings.ApprovalRule{rule}}))
	result, err := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).Evaluate(t.Context(), hitl.ProposedAction{Invocation: hitl.ActionInvocation{
		Tool: "command", NativeCommand: toolcontract.ExternalLaunchForm(), ActionEntry: hitl.ActionEntry{EntryTool: "command"},
		BoundStages: []toolcontract.ExecutionStage{{Argv: argv}},
	}})
	testutil.FailErr(t, "evaluate the installed program", err)
	return result
}

// A rule on a subcommand holds behind every option the installed program takes
// before it, and for no other subcommand.
func TestSubcommandRulesHoldBehindTheInstalledProgramsOptions(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load the command catalog", err)
	for _, spec := range catalog.Commands {
		program := spec.InstalledProgram
		if program == nil {
			continue
		}
		leads := [][]string{nil}
		for _, option := range program.Options {
			leads = append(leads, []string{option})
		}
		for _, option := range program.ValueOptions {
			leads = append(leads, []string{option + "=status"})
			if !slices.Contains(program.AnsweringOptions, option) {
				leads = append(leads, []string{option, "status"})
			}
		}
		for _, other := range catalog.Commands {
			words := strings.Fields(other.Name)
			if len(words) < 2 || words[0] != spec.Name {
				continue
			}
			for _, lead := range leads {
				argv := slices.Concat([]string{"/opt/tools/" + spec.Name}, lead, words[1:])
				if !installedProgramDenied(t, other.Name, argv...) {
					t.Errorf("a rule on %s missed %q", other.Name, argv)
				}
				if argv = slices.Concat([]string{spec.Name}, lead, []string{"gc"}); installedProgramDenied(t, other.Name, argv...) {
					t.Errorf("a rule on %s stopped %q", other.Name, argv)
				}
			}
		}
	}
}

func TestSubcommandRulesFollowWhatTheInstalledGitRuns(t *testing.T) {
	for _, tc := range []struct {
		rule   string
		argv   []string
		denied bool
	}{
		{"git push", []string{"git", "-P", "--git-dir", ".git", "-c", "a.b=c", "push"}, true},
		{"git push", []string{"git", "--git-dir", "push", "status"}, false},
		{"git push", []string{"git", "commit", "-m", "push"}, false},
		{"git push", []string{"/usr/lib/git-core/git-push"}, true},
		{"git push", []string{"git-shell"}, false},
		{"git add", []string{"git", "stage", "a.txt"}, true},
		{"git stash list", []string{"git", "-P", "stash", "list"}, true},
		{"git stash list", []string{"git", "-P", "stash", "drop"}, false},
		// An alias or an option not known here may run any subcommand.
		{"git push", []string{"git", "-c", "alias.x=push", "x"}, true},
		{"git push", []string{"git", "--new-option", "status"}, true},
		{"rm", []string{"git", "x"}, false},
		{"git push", []string{"git", "--help", "push"}, false},
		{"git push", []string{"git", "help", "push"}, false},
		{"git push", []string{"git"}, false},
	} {
		if denied := installedProgramDenied(t, tc.rule, tc.argv...); denied != tc.denied {
			t.Errorf("a rule on %s for %q: denied %v, want %v", tc.rule, tc.argv, denied, tc.denied)
		}
	}
}

// A rule on a command holds when an installed program starts it, and not when
// the command's name is only among that program's words.
func TestToolRulesHoldForAProgramAnotherOneStarts(t *testing.T) {
	for rule, lines := range map[string]map[string][]string{
		"rg": {
			"asks": {
				`/usr/bin/env -C sub A=b rg x`, `env -- A=1 rg x`, `env -iC sub rg x`, `env -S 'rg x'`, `env '--split-string=A=1 rg x'`, `env -iS 'rg x'`,
				`bash -c 'A=1; rg x'`, `bash -c 'A=1 rg x'`, `bash -c 'if true; then rg x; fi'`, `bash -c 'echo "$(rg x)"'`, `bash -c '\rg x'`,
				`bash -c -- 'rg x'`, `bash -c -e 'rg x'`, `bash -eo pipefail -c 'rg x'`, `bash --rcfile f -c 'rg x'`, `sh -c 'rg "$1"' sh x`,
				`timeout -vk 1 5 rg x`, `timeout -k1 5 rg x`, `nice -n5 rg x`, `xargs --max-args 1 rg x`, `xargs --max-procs=4 rg x`, `xargs --replace rg {}`,
				`command -p rg x`, `sudo -u me A=1 rg x`, `sudo -nu me rg x`, `setsid -w rg x`, `stdbuf -oL rg x`, `stdbuf --output L rg x`,
				`find . -exec rg x {} ';'`, `find . -name a -exec echo {} + -ok rg x {} ';'`, `bash -c 'eval rg x'`,
				`pwsh -NoProfile -Command rg x`, `pwsh -command 'rg x'`, `pwsh --com rg x`, `pwsh -WD sub -C rg x`, `pwsh -EncodedCommand cgBnACAAeAA=`, `pwsh -ec cgBnACAAeAA=`,
			},
			"does not ask": {
				`env -C rg ls`, `env -u rg ls`, `env -S 'ls rg'`, `cat rg`, `timeout -s rg 5 ls`,
				`python3 script.py -m rg`, `python3 -c code -m rg`, `python3 -m rg`, `python3 -W ignore script.py -m rg`,
				`bash script.sh -c 'rg x'`, `bash script.sh -check rg`, `bash -- script.sh -c 'rg x'`, `bash -o pipefail script.sh -c 'rg x'`, `bash -c 'ls rg'`, `bash -c ls 'rg x'`,
				`command -v rg`, `command -pV rg`, `sudo -l rg`, `find . -name rg`, `find . -exec ls rg ';'`, `pwsh -File script.ps1 -c rg`,
			},
		},
		"env":  {"asks": {`env -C sub rg x`}},
		"stat": {"does not ask": {`python3 -m stat`}},
		"git push": {
			"asks":         {`timeout -k 1 5 env git -P push`, `bash -c 'cd sub && git push'`, `bash -c 'git "$X"'`},
			"does not ask": {`env git status`, `bash -c 'git status; echo push'`},
		},
	} {
		for want, commands := range lines {
			for _, line := range commands {
				stage, err := exec.StagesFromCommandLine(line)
				testutil.FailErr(t, "read "+line, err)
				if denied := installedProgramDenied(t, rule, append([]string{stage[0].Name}, stage[0].Args...)...); denied != (want == "asks") {
					t.Errorf("a rule on %s for %q: matched %v", rule, line, denied)
				}
			}
		}
	}
}

// Words that name no command ask wherever the person has a rule on a command,
// and only there.
func TestACommandThatTheWordsDoNotNameAsks(t *testing.T) {
	unread := []string{
		`bash -c '"$@"' _ rg x`, `bash -c '$X y'`, `env bash -c '"$X"'`, `bash -c 'eval "$X"'`, `bash -c '/bin/r? x'`, `bash -c 'if'`,
		`pwsh -Command:rg x`, `pwsh -Command -`, `pwsh -EncodedCommand x`,
	}
	named := []string{`bash -c 'ls "$X"'`, `bash -c '~/bin/tool x'`, `bash script.sh "$X"`, `pwsh -NoLogo -File a.ps1 -c x`, `ls x`, `python3.12 -m json.tool`}
	for _, tc := range []struct {
		rule settings.ApprovalRule
		asks bool
	}{
		{settings.ApprovalRule{Category: settings.ApprovalCategoryTool, Pattern: "rg", Effect: settings.ApprovalEffectAsk}, true},
		{settings.ApprovalRule{Category: settings.ApprovalCategoryTool, Pattern: "git *", Effect: settings.ApprovalEffectDeny}, true},
		{settings.ApprovalRule{Category: settings.ApprovalCategoryCommand, Pattern: "npm publish*", Effect: settings.ApprovalEffectDeny}, true},
		{settings.ApprovalRule{Category: settings.ApprovalCategoryPath, Pattern: "*.pem", Effect: settings.ApprovalEffectAsk}, false},
		{settings.ApprovalRule{Category: settings.ApprovalCategoryMCP, Pattern: "*", Effect: settings.ApprovalEffectAsk}, false},
	} {
		check := func(want bool, lines []string) {
			for _, line := range lines {
				stage, err := exec.StagesFromCommandLine(line)
				testutil.FailErr(t, "read "+line, err)
				result := installedProgramAnswer(t, tc.rule, append([]string{stage[0].Name}, stage[0].Args...))
				if asked := result.Required() && slices.Contains(result.Decision.Gates(), api.GateUnreadCommand); asked != want || result.Denied {
					t.Errorf("with a rule on %s, %q: asked %v, denied %v", tc.rule.Pattern, line, asked, result.Denied)
				}
			}
		}
		check(tc.asks, unread)
		check(false, named)
	}
}

// A rule on a command's words holds for the command that another program starts.
func TestCommandRulesHoldForAProgramAnotherOneStarts(t *testing.T) {
	rule := settings.ApprovalRule{Category: settings.ApprovalCategoryCommand, Pattern: "pip install *", Effect: settings.ApprovalEffectDeny}
	for line, want := range map[string]bool{
		`pip install x`: true, `env pip install x`: true, `bash -c 'cd sub && pip install x'`: true, `python3 -m pip install x`: true, `python3.12 -I -m pip install x`: true,
		`pip list`: false, `python3 -m pip list`: false, `python3 pip install x`: false, `echo pip install x`: false,
	} {
		stage, err := exec.StagesFromCommandLine(line)
		testutil.FailErr(t, "read "+line, err)
		if denied := installedProgramAnswer(t, rule, append([]string{stage[0].Name}, stage[0].Args...)).Denied; denied != want {
			t.Errorf("%q: denied %v", line, denied)
		}
	}
}

// An ask names every rule that matches, and its quiet covers exactly those: with
// all of them quiet the action is, and with one of them left it still asks.
func TestAnAskNamesAndQuietsEveryRuleThatMatches(t *testing.T) {
	const status, push, family = "tool:git status", "tool:git push", "tool:git *"
	gitStatus, gitPush := []string{"git", "status"}, []string{"git", "push"}
	for name, tc := range map[string]struct {
		device, project, asks []string
		stages                [][]string
		check                 bool
	}{
		"decided":                       {device: []string{status, push, "tool:*"}, asks: []string{status, "tool:*"}, stages: [][]string{{"git", "-P", "status"}}},
		"decided by the family":         {device: []string{family, push}, asks: []string{family}, stages: [][]string{gitStatus}},
		"undecided":                     {device: []string{status, push}, asks: []string{status, push}, stages: [][]string{{"git", "--new-option", "push"}}},
		"undecided, one rule for all":   {device: []string{family}, asks: []string{family}, stages: [][]string{{"git", "x"}}},
		"undecided, one and all":        {device: []string{push, family}, asks: []string{push, family}, stages: [][]string{{"git", "x"}}},
		"several stages":                {device: []string{status, push}, asks: []string{status, push}, stages: [][]string{gitStatus, gitPush}},
		"started by a shell":            {device: []string{status, push}, asks: []string{status, push}, stages: [][]string{{"sh", "-c", "git status; git push"}}},
		"started by env":                {device: []string{"tool:env", push}, asks: []string{"tool:env", push}, stages: [][]string{{"env", "git", "push"}}},
		"the command tool":              {device: []string{"tool:command"}, asks: []string{"tool:command"}, stages: [][]string{{"git", "x"}}},
		"its words and its command":     {device: []string{"command:env *", push}, asks: []string{"command:env *", push}, stages: [][]string{{"env", "git", "push"}}},
		"the command and what ran it":   {device: []string{push, "tool:command"}, asks: []string{push, "tool:command"}, stages: [][]string{gitPush}},
		"the command and its check":     {device: []string{push, "tool:verify"}, asks: []string{push, "tool:verify"}, stages: [][]string{gitPush}, check: true},
		"the command and what it needs": {device: []string{push, "host_resource:docker"}, asks: []string{push, "host_resource:docker"}, stages: [][]string{gitPush}},
		"both layers":                   {device: []string{family}, project: []string{status}, asks: []string{family, status}, stages: [][]string{gitStatus}},
		"one rule in both layers":       {device: []string{status}, project: []string{status}, asks: []string{status}, stages: [][]string{gitStatus}},
	} {
		t.Run(name, func(t *testing.T) {
			layer := func(names []string) (rules []settings.ApprovalRule) {
				for _, name := range names {
					category, pattern, _ := strings.Cut(name, ":")
					rules = append(rules, settings.ApprovalRule{Category: settings.ApprovalCategory(category), Pattern: pattern, Effect: settings.ApprovalEffectAsk})
				}
				return rules
			}
			stageBundledApprovals(t, nil)
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			sources := settingstest.EmptySources()
			sources.ApprovalRules = staticApprovalRuleSource{layers: settings.ApprovalRuleLayers{Device: layer(tc.device), Project: layer(tc.project)}}
			action := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{Tool: "command", NativeCommand: toolcontract.ExternalLaunchForm(), ActionEntry: hitl.ActionEntry{EntryTool: "command", Check: tc.check}},
				Resources:  hitl.ActionResources{HostResources: []string{"docker"}}, Scope: hitl.ActionScope{SessionID: "chat"},
				Execution: hitl.ActionExecution{Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy}},
			}
			for _, argv := range tc.stages {
				action.Invocation.BoundStages = append(action.Invocation.BoundStages, toolcontract.ExecutionStage{Argv: argv, CommandLine: strings.Join(argv, " ")})
			}
			result, err := settings.NewRuleApprovalGate(store, sources).Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate the launch", err)
			var asks []string
			for _, match := range result.MatchedRules {
				asks = append(asks, match.Category+":"+match.Pattern)
			}
			slices.Sort(asks)
			slices.Sort(tc.asks)
			if asks = slices.Compact(asks); !result.Required() || !slices.Equal(asks, tc.asks) {
				t.Fatalf("the ask names %q, want %q", asks, tc.asks)
			}
			var quiets []string
			for _, option := range hitl.QuietOptions(action, result.Decision, nil, nil) {
				for _, delta := range option.Authority {
					quiets = append(quiets, strings.TrimPrefix(delta.AskQuiet.Key, "user_rule:"))
				}
			}
			slices.Sort(quiets)
			if !slices.Equal(quiets, tc.asks) {
				t.Fatalf("the quiet covers %q, want %q", quiets, tc.asks)
			}
			for left := range len(quiets) + 1 {
				quiet := hitl.DecisionFullyQuieted(result.Decision, nil, hitl.GrantKey(action).String(), func(key string) bool {
					i := slices.Index(quiets, strings.TrimPrefix(key, "user_rule:"))
					return i >= 0 && i != left
				})
				if want := left == len(quiets); quiet != want {
					t.Errorf("quiet with all but %q = %v, want %v", append(quiets, "none")[left], quiet, want)
				}
			}
		})
	}
}

// A program that is no host command is not the host tool its name spells.
func TestToolRulesLeaveOtherProgramsOfTheirName(t *testing.T) {
	for _, tool := range []string{"task", "watch", "write", "fetch", "search"} {
		for _, rule := range []string{tool, tool[:3] + "*"} {
			for _, program := range []string{"./" + tool, "/usr/bin/" + tool} {
				if installedProgramDenied(t, rule, program, "x") {
					t.Errorf("a rule on %s stopped %s", rule, program)
				}
			}
		}
		if !installedProgramDenied(t, "command", "./"+tool) {
			t.Errorf("a rule on command missed ./%s", tool)
		}
	}
}

// A rule saved for the verify tool judges the commands of a check, and no other
// command of the same program.
func TestRulesForVerifyJudgeTheCommandsOfACheck(t *testing.T) {
	for _, effect := range []settings.ApprovalEffect{settings.ApprovalEffectAsk, settings.ApprovalEffectDeny} {
		t.Run(string(effect), func(t *testing.T) {
			stageBundledApprovals(t, []settings.ApprovalRule{{
				Category: settings.ApprovalCategoryTool, Pattern: "verify", Effect: effect,
			}})
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			approval := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			child := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
				Tool: "go", ActionEntry: hitl.ActionEntry{EntryTool: "command", Check: true},
				BoundStages: []toolcontract.ExecutionStage{{Argv: []string{"go", "mod", "init", "example.com/x"}}},
			}}
			result, err := approval.Evaluate(t.Context(), child)
			testutil.FailErr(t, "evaluate check command", err)
			if result.Denied != (effect == settings.ApprovalEffectDeny) || !result.Denied && !result.Required() {
				t.Fatalf("verify %s rule was missed: %+v", effect, result)
			}
			child.Invocation.Check = false
			result, err = approval.Evaluate(t.Context(), child)
			testutil.FailErr(t, "evaluate other command", err)
			if result.Denied || len(result.MatchedRules) != 0 {
				t.Fatalf("a verify rule judged a command outside the check: %+v", result)
			}
		})
	}
}

// A stored rule for any name of an operation judges the operation under every
// other name it runs under.
func TestToolRulesReachEveryNameOfAnOperation(t *testing.T) {
	operations, err := toolcontract.CommandOperations()
	testutil.FailErr(t, "list command operations", err)
	for _, retired := range operations {
		names, err := toolcontract.OperationNames(retired)
		testutil.FailErr(t, "names of "+retired, err)
		stageBundledApprovals(t, []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: retired, Effect: settings.ApprovalEffectDeny}})
		store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
		testutil.FailErr(t, "create approval store", err)
		approval := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
		forms, _ := toolcontract.RetiredCommandForms(retired)
		for _, name := range append(names, forms...) {
			result, err := approval.Evaluate(t.Context(), hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: name}})
			testutil.FailErr(t, "evaluate "+name, err)
			if !result.Denied {
				t.Errorf("a rule on %s missed %s", retired, name)
			}
		}
	}
}

func TestNativeRuleSpecificityFollowsTheBoundForm(t *testing.T) {
	for _, exact := range []string{"kill", "command_stop", "process_signal", "command"} {
		for _, first := range []bool{false, true} {
			rules := []settings.ApprovalRule{
				{Category: settings.ApprovalCategoryTool, Pattern: exact, Effect: settings.ApprovalEffectAsk},
				{Category: settings.ApprovalCategoryTool, Pattern: "*", Effect: settings.ApprovalEffectAsk},
			}
			if !first {
				rules[0], rules[1] = rules[1], rules[0]
			}
			stageBundledApprovals(t, rules)
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			approval := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			for _, form := range []string{"kill", "pkill"} {
				action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
					Tool: "process_signal", NativeCommand: form, ActionEntry: hitl.ActionEntry{EntryTool: "command"},
				}}
				result, err := approval.Evaluate(t.Context(), action)
				testutil.FailErr(t, "evaluate process rule", err)
				want := exact
				if exact == "kill" && form == "pkill" {
					want = "*"
				}
				if !result.Required() || len(result.MatchedRules) == 0 || result.MatchedRules[0].Pattern != want {
					t.Errorf("%s under %+v matched %+v, want %s", form, rules, result.MatchedRules, want)
				}
			}
		}
	}
}

// A rule about a program's stage is cited before one that also covers the
// command that ran it, however either is written.
func TestStageRuleOutranksARuleAboutItsEntry(t *testing.T) {
	action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "delete", NativeCommand: "rm", ActionEntry: hitl.ActionEntry{EntryTool: "command"}}}
	for _, stage := range []string{"rm", "delete", "del*"} {
		for _, entry := range []string{"command", "comm*", "*"} {
			stageBundledApprovals(t, []settings.ApprovalRule{
				{Category: settings.ApprovalCategoryTool, Pattern: entry, Effect: settings.ApprovalEffectAsk},
				{Category: settings.ApprovalCategoryTool, Pattern: stage, Effect: settings.ApprovalEffectAsk},
			})
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
			testutil.FailErr(t, "create approval store", err)
			result, err := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).Evaluate(t.Context(), action)
			testutil.FailErr(t, "evaluate stage", err)
			if len(result.MatchedRules) == 0 || result.MatchedRules[0].Pattern != stage {
				t.Errorf("%s and %s matched %+v", stage, entry, result.MatchedRules)
			}
		}
	}
}
