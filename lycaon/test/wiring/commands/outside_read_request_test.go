//go:build darwin || linux

package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Naming an outside place in read_path changes nothing about the question: the
// command raises the card it raises without it, and the yes opens the place.
func TestAnOutsideFolderInReadPathAsksAndOpens(t *testing.T) {
	p := newProgramHost(t)
	for name, form := range map[string]struct{ command, request string }{
		"list":               {"ls {outside}", "{outside}"},
		"list with a slash":  {"ls -la {outside}/", "{outside}/"},
		"list by a relation": {"ls {relative}", "{outside}"},
		"list a subfolder":   {"ls {outside}/logs", "{outside}"},
		"tail a file":        {"tail -n 1 {outside}/logs/run.log", "{outside}"},
		"tail the named":     {"tail -n 1 {outside}/logs/run.log", "{outside}/logs/run.log"},
		"tail by a relation": {"tail -n 1 {relative}/logs/run.log", "{outside}"},
		"list then tail":     {"ls {outside}/logs && tail -n 1 {outside}/logs/run.log", "{outside}"},
		"list in a pipe":     {"ls {outside}/logs | tail -n 1", "{outside}"},
		"enter and list":     {"cd {outside} && ls logs", "{outside}"},
		"test a folder":      {"test -d {outside}/logs && echo logs", "{outside}"},
		"test then list":     {"[ -d {outside}/logs ] && ls {outside}/logs", "{outside}"},
		"tails by relation":  {"tail -n 1 {relative}/logs/*.log", "{outside}"},
		"loop over files":    {"for f in {outside}/logs/*.log; do tail -n 1 \"$f\"; done", "{outside}"},
		"several tails":      {"tail -n 1 {outside}/logs/*.log", "{outside}"},
	} {
		for _, requested := range []bool{false, true} {
			t.Run(name+"/"+map[bool]string{false: "plain", true: "read_path"}[requested], func(t *testing.T) {
				outside := outsideCommandFolder(t)
				testutil.FailErr(t, "create the folder", os.Mkdir(filepath.Join(outside, "logs"), 0o700))
				testutil.FailErr(t, "seed the file", os.WriteFile(filepath.Join(outside, "logs", "run.log"), []byte("first\nlast run.log logs\n"), 0o600))
				project := t.TempDir()
				relative, err := filepath.Rel(project, outside)
				testutil.FailErr(t, "relate the folders", err)
				places := strings.NewReplacer("{outside}", outside, "{relative}", relative)
				args := map[string]any{"command": places.Replace(form.command)}
				if requested {
					args["capability_request"] = map[string]any{"read_path": []any{places.Replace(form.request)}}
				}
				s := p.withClientAt(t, project, programModel(args), wire.CreateSessionRequest{}, "")
				s.h.SeedProgress(t, t.Context(), s.session)
				plans := answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string { return plan.RecommendedOptionID }, func() {})
				outcome := s.outcome(t, "program-1")
				if len(plans) == 0 {
					t.Errorf("nobody was asked: %+v %+v", outcome, outcome.Refusal)
				}
				if outcome.State != "completed" || outcome.Status != 0 || !strings.Contains(outcome.Stdout, "log") {
					t.Errorf("the answer did not open the place after %d cards: %+v %+v", len(plans), outcome, outcome.Refusal)
				}
			})
		}
	}
}
