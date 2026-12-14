package native

import (
	"testing"

	"github.com/lycaon/lycaon/internal/tools/objective"
)

func TestSuiteProtocolRequiresExecutedSelectedTest(t *testing.T) {
	run := `{"Action":"run","Package":"game","Test":"TestMove"}` + "\n"
	pass := `{"Action":"pass","Package":"game","Test":"TestMove"}` + "\n"
	skip := `{"Action":"skip","Package":"game","Test":"TestMove"}` + "\n"
	fail := `{"Action":"fail","Package":"game","Test":"TestMove"}` + "\n"
	pkg := `{"Action":"pass","Package":"game"}` + "\n"
	for _, c := range []struct {
		name, output, selector string
		count                  int
		verdict                string
		skipped                bool
	}{
		{"passed", run + pass + pkg, "game::TestMove", 1, "pass", false},
		{"failed", run + fail + pkg, "game", 1, "fail", false},
		{"empty", pkg, "game", 0, "pass", false},
		{"other selector", run + pass + pkg, "game::Other", 0, "pass", false},
		{"skipped", run + skip + pkg, "game", 0, "pass", true},
		{"unterminated", run + pass, "game", 0, "", false},
		{"no start", pass + pkg, "game", 0, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, v, skipped := objective.GoSuiteObservation(c.output, c.selector)
			if n != c.count || v != c.verdict || skipped != c.skipped {
				t.Fatalf("%d %q %v", n, v, skipped)
			}
		})
	}
	for _, c := range []struct {
		cmd string
		ok  bool
	}{{"go test -json ./...", true}, {"external -- go test -json ./...", true}, {"cat suite.json", false}, {"go test -json | cat", false}, {"go test -json -exec fake", false}} {
		if got := objective.GoJSONChecker(c.cmd); got != c.ok {
			t.Errorf("checker %q=%t", c.cmd, got)
		}
	}
}
