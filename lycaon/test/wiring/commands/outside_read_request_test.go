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
		"list a link":        {"ls linked/", "{outside}"},
		"tail over a link":   {"tail -n 1 linked/logs/run.log", "{outside}"},
		"tails over a link":  {"tail -n 1 linked/logs/*.log", "{outside}"},
	} {
		for _, requested := range []bool{false, true} {
			t.Run(name+"/"+map[bool]string{false: "plain", true: "read_path"}[requested], func(t *testing.T) {
				outside := outsideCommandFolder(t)
				testutil.FailErr(t, "create the folder", os.Mkdir(filepath.Join(outside, "logs"), 0o700))
				testutil.FailErr(t, "seed the file", os.WriteFile(filepath.Join(outside, "logs", "run.log"), []byte("first\nlast run.log logs\n"), 0o600))
				project := t.TempDir()
				testutil.FailErr(t, "link the folder", os.Symlink(outside, filepath.Join(project, "linked")))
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

// A change of a file outside the project asks once, whether the command's words
// name the file, lead to it over a link, or only the text of a patch names it. A
// yes changes it and a no leaves it alone.
func TestAChangeOfAnOutsideFileAsksOnce(t *testing.T) {
	p := newProgramHost(t)
	for name, form := range map[string]string{
		"edit":                 "sed -i s/old/new/ {outside}/notes.txt",
		"edit over a link":     "sed -i s/old/new/ linked/notes.txt",
		"copy":                 "echo new > made.txt && cp made.txt {outside}/notes.txt",
		"copy over a link":     "echo new > made.txt && cp made.txt linked/notes.txt",
		"redirect":             "echo new > {outside}/notes.txt",
		"redirect over a link": "echo new > linked/notes.txt",
		"patch":                "patch -p0 <<'END'\n--- {outside}/notes.txt\n+++ {outside}/notes.txt\n@@ -1 +1 @@\n-old\n+new\nEND",
		"patch over a link":    "patch <<'END'\n--- linked/notes.txt\n+++ linked/notes.txt\n@@ -1 +1 @@\n-old\n+new\nEND",
	} {
		for _, approved := range []bool{true, false} {
			t.Run(name+"/"+map[bool]string{false: "declined", true: "approved"}[approved], func(t *testing.T) {
				outside, project := outsideCommandFolder(t), t.TempDir()
				file := filepath.Join(outside, "notes.txt")
				testutil.FailErr(t, "seed the file", os.WriteFile(file, []byte("old\n"), 0o600))
				testutil.FailErr(t, "link the folder", os.Symlink(outside, filepath.Join(project, "linked")))
				args := map[string]any{"command": strings.ReplaceAll(form, "{outside}", outside)}
				s := p.withClientAt(t, project, programModel(args), wire.CreateSessionRequest{}, "")
				s.h.SeedProgress(t, t.Context(), s.session)
				plans := answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string {
					if !approved {
						return ""
					}
					return plan.RecommendedOptionID
				}, func() {})
				got, err := os.ReadFile(file)
				testutil.FailErr(t, "read the file", err)
				want := map[bool]string{false: "old\n", true: "new\n"}[approved]
				if len(plans) != 1 || string(got) != want {
					t.Errorf("%d cards and %q, want 1 and %q: %+v", len(plans), got, want, s.outcome(t, "program-1"))
				}
			})
		}
	}
}

// A requested path may be written the way the command writes it. Inside the
// call's folder it asks nobody; outside it asks about the place it names.
func TestRequestedPathsMayBeRelative(t *testing.T) {
	p := newProgramHost(t)
	for name, tc := range map[string]struct {
		command string
		request map[string]any
		asks    bool
	}{
		"read inside":     {"cat notes/board.txt", map[string]any{"read_path": []any{"notes/board.txt"}}, false},
		"write inside":    {"cp notes/board.txt notes/copy.txt && cat notes/copy.txt", map[string]any{"write_root": "notes"}, false},
		"read by name":    {"cat {relative}/board.txt", map[string]any{"read_path": "{relative}"}, true},
		"read named file": {"cat {relative}/board.txt", map[string]any{"read_path": []any{"{relative}/board.txt"}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			outside, project := outsideCommandFolder(t), t.TempDir()
			notes := filepath.Join(project, "notes")
			testutil.FailErr(t, "create the folder", os.Mkdir(notes, 0o700))
			for _, folder := range []string{outside, notes} {
				testutil.FailErr(t, "seed the file", os.WriteFile(filepath.Join(folder, "board.txt"), []byte("board\n"), 0o600))
			}
			relative, err := filepath.Rel(project, outside)
			testutil.FailErr(t, "relate the folders", err)
			request := map[string]any{}
			for field, value := range tc.request {
				if list, ok := value.([]any); ok {
					request[field] = []any{strings.ReplaceAll(list[0].(string), "{relative}", relative)}
				} else {
					request[field] = strings.ReplaceAll(value.(string), "{relative}", relative)
				}
			}
			args := map[string]any{"command": strings.ReplaceAll(tc.command, "{relative}", relative), "capability_request": request}
			s := p.withClientAt(t, project, programModel(args), wire.CreateSessionRequest{}, "")
			s.h.SeedProgress(t, t.Context(), s.session)
			plans := answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string { return plan.RecommendedOptionID }, func() {})
			outcome := s.outcome(t, "program-1")
			if asked := len(plans) > 0; asked != tc.asks {
				t.Errorf("asked = %t, want %t: %+v", asked, tc.asks, plans)
			}
			if outcome.State != "completed" || outcome.Status != 0 || !strings.Contains(outcome.Stdout, "board") {
				t.Errorf("the command did not run: %+v %+v", outcome, outcome.Refusal)
			}
		})
	}
}
