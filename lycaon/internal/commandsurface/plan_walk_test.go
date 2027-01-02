package commandsurface_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
)

func TestWalkPlanReachesEveryCommand(t *testing.T) {
	cases := []struct{ name, program, want string }{
		{"pipeline and conditional", "if true; then { pwd | sort; }; elif false; then head; else tail; fi", "true pwd sort false head tail"},
		{"loop tests and items", "while test ok; do wc; done; for i in $(date); do echo; done", "test wc date echo"},
		{"case arms", "case $(pwd) in $(basename)) printf;; *) echo;; esac", "pwd basename printf echo"},
		{"function, trap and timed pipeline", "f() { pwd; }; trap 'echo done' EXIT; time cat | sort", "pwd echo cat sort"},
		{"redirects and here document", "cat > $(pwd) <<END\n$(date)\nEND\n", "pwd date cat"},
		{"scalar and array assignments", "a[$(id)]=$(pwd); b=($(date) $(wc)); export x=$(ls) y", "id pwd = date wc = ls"},
		{"parameter and brace expansion", "echo \"${x:-$(pwd)}\" {$(date),$(wc)}", "pwd date wc echo"},
		{"test expression", "[[ ( -n $(pwd) && $(date) == $(wc) ) ]]", "pwd date wc"},
		{"arithmetic operands", "(( -$(pwd) + $(date) )); echo $(( $(wc) + 1 ))", "pwd date wc echo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := parseProgram(t, tc.program)
			var got []string
			commandsurface.WalkPlan(plan.Statements, commandsurface.PlanVisitor{Command: func(command commandsurface.CommandNode) {
				cmd, ok := command.(commandsurface.SimpleCommand)
				if !ok {
					return
				}
				if len(cmd.Words) == 0 {
					got = append(got, "=")
					return
				}
				name, ok := commandsurface.StaticWordText(cmd.Words[0])
				if !ok {
					t.Fatalf("unexpected dynamic command in %q", tc.program)
				}
				got = append(got, name)
			}})
			if !slices.Equal(got, strings.Fields(tc.want)) {
				t.Fatalf("visited %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStaticWordTextRequiresAnEntirelyLiteralWord(t *testing.T) {
	plan := parseProgram(t, `echo pre'fix'"ed" '' "$value" plain$(pwd)`)
	cmd := plan.Statements[0].Command.(commandsurface.SimpleCommand)
	words := append(slices.Clone(cmd.Words[1:]), commandsurface.DeferredWord{})
	for i, tc := range []struct {
		want  string
		known bool
	}{{"prefixed", true}, {"", true}, {"", false}, {"", false}, {"", false}} {
		if got, known := commandsurface.StaticWordText(words[i]); got != tc.want || known != tc.known {
			t.Errorf("word %d = (%q, %v), want (%q, %v)", i, got, known, tc.want, tc.known)
		}
	}
}
