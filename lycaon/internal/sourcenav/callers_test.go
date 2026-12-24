package sourcenav

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

func rewrite(path, before, after string) api.FileEditSnapshot {
	return api.FileEditSnapshot{RootID: "r1", Path: path, Before: &before, After: after}
}

const twoFunctions = "package a\n\nfunc Kept() { x() }\n\nfunc Gone() { y() }\n"

// oneChangedOneGone changes Kept and removes Gone.
var oneChangedOneGone = rewrite("a.go", twoFunctions, "package a\n\nfunc Kept() { z() }\n")

type callersCase struct {
	svc   *Service
	asked []CallersQuestion
}

func newCallersCase(answer func(CallersQuestion) CallersAnswer) *callersCase {
	c := &callersCase{}
	c.svc = NewService(func(_ context.Context, q CallersQuestion) CallersAnswer {
		c.asked = append(c.asked, q)
		return answer(q)
	})
	c.svc.BeginTurn("s", "t")
	return c
}

func (c *callersCase) note(t *testing.T, edits ...api.FileEditSnapshot) Note {
	t.Helper()
	pending, _ := c.svc.Prepare(t.Context(), EvaluateInput{
		SessionID: "s", TurnID: "t", CallerID: "c", EnabledPolicies: map[string]bool{PolicyCallers: true},
		Observation: guidance.SourceNavObservation{Edits: edits},
	})
	c.svc.Settle(pending, true, pending.HasNote())
	return pending.Note
}

func found(sites ...CallSite) CallersAnswer {
	return CallersAnswer{Outcome: CallersFound, Sites: sites}
}

// Only a full answer can say where a function is called, and no answer is told
// as if nothing called it.
func TestANoteAboutCallersNeedsAnAnswer(t *testing.T) {
	site := CallSite{Path: "use.go", Line: 7}
	for _, tc := range []struct {
		name   string
		answer CallersAnswer
		want   string
	}{
		{"unknown", CallersAnswer{}, ""},
		{"unknown with some calls", CallersAnswer{Sites: []CallSite{site}, Mentions: 3}, ""},
		{"no calls", found(), ""},
		{"no calls in what could be read", CallersAnswer{Outcome: CallersInPart, InPart: 2}, ""},
		{"calls in what could be read", CallersAnswer{Outcome: CallersInPart, InPart: 2, Sites: []CallSite{site}}, "use.go:7"},
		{"calls", found(site), "use.go:7"},
		{"uncertain calls", found(CallSite{Path: "use.go", Line: 8, Uncertain: true}), "use.go:8"},
		{"too many files", CallersAnswer{Outcome: CallersTooMany, Mentions: 412}, "412"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCallersCase(func(CallersQuestion) CallersAnswer { return tc.answer })
			note := c.note(t, oneChangedOneGone)
			if len(c.asked) == 0 || (note.Summary != "") != (tc.want != "") || !strings.Contains(note.Summary, tc.want) {
				t.Fatalf("asked %v, note %+v, want %q", c.asked, note, tc.want)
			}
		})
	}
}

// The questions of one result share one limit, and the functions whose calls
// break are asked about first.
func TestQuestionsOfOneResultShareOneLimit(t *testing.T) {
	c := newCallersCase(func(q CallersQuestion) CallersAnswer {
		return CallersAnswer{Outcome: CallersFound, FilesRead: q.MaxFiles/2 + 1, BytesRead: q.MaxBytes}
	})
	c.note(t, oneChangedOneGone, rewrite("b.go", twoFunctions, "package a\n\nfunc Kept() { x() }\n"))
	var order []string
	files, bytes := 0, 0
	for _, q := range c.asked {
		order = append(order, fmt.Sprintf("%s in %s at %d", q.Name, q.Path, q.Line))
		files, bytes = files+q.MaxFiles/2+1, bytes+q.MaxBytes
	}
	if want := "[Gone in a.go at 0 Gone in b.go at 0 Kept in a.go at 3]"; fmt.Sprint(order) != want {
		t.Fatalf("asked %v, want %s", order, want)
	}
	if files > MaxCallerFiles || bytes > MaxCallerBytes {
		t.Fatalf("read up to %d files and %d bytes", files, bytes)
	}
}

// The calls beside a changed function were in front of whoever changed it.
// Those of a removed one are broken wherever they are.
func TestCallsInEditedFilesMatterWhenTheFunctionIsGone(t *testing.T) {
	c := newCallersCase(func(CallersQuestion) CallersAnswer {
		return found(CallSite{Path: "a.go", Line: 2}, CallSite{Path: "other.go", Line: 5})
	})
	changed := c.note(t, rewrite("a.go", "package a\n\nfunc F() { x() }\n", "package a\n\nfunc F() { y() }\n"))
	if !strings.Contains(changed.Summary, "other.go:5") || strings.Contains(changed.Summary, "a.go:2") {
		t.Fatalf("changed: %+v", changed)
	}
	gone := c.note(t, rewrite("a.go", "package a\n\nfunc F() { x() }\n", "package a\n"))
	if !strings.Contains(gone.Summary, "other.go:5") || !strings.Contains(gone.Summary, "a.go:2") {
		t.Fatalf("removed: %+v", gone)
	}
}

// A turn hears once about a function that changes again and again, and again
// when it is removed.
func TestATurnHearsOnceAboutAFunction(t *testing.T) {
	c := newCallersCase(func(CallersQuestion) CallersAnswer { return found(CallSite{Path: "use.go", Line: 7}) })
	body := func(n int) string { return fmt.Sprintf("package a\n\nfunc F() int { return %d }\n", n) }
	var given []bool
	for _, edit := range []api.FileEditSnapshot{
		rewrite("a.go", body(1), body(2)), rewrite("a.go", body(2), body(3)), rewrite("a.go", body(3), "package a\n"),
	} {
		given = append(given, c.note(t, edit).Summary != "")
	}
	if fmt.Sprint(given) != "[true false true]" {
		t.Fatalf("notes given: %v", given)
	}
}

// However many calls there are, the note fits and accounts for each of them.
func TestANoteAccountsForEveryCall(t *testing.T) {
	for _, total := range []int{1, 2, 5, 40, 300} {
		var sites []CallSite
		for i := range total {
			sites = append(sites, CallSite{Path: fmt.Sprintf("internal/some/longer/path/file_%03d.go", i), Line: 100 + i})
		}
		note := newCallersCase(func(CallersQuestion) CallersAnswer { return found(sites...) }).note(t, oneChangedOneGone)
		listed := strings.Count(note.Summary, "file_")
		if listed == 0 || len(note.Summary) > guidance.MaxSourceNavigationNoteBytes {
			t.Fatalf("%d calls: note %q", total, note.Summary)
		}
		if rest := total - listed; rest > 0 && !strings.Contains(note.Summary, fmt.Sprintf(" %d more", rest)) {
			t.Fatalf("%d calls, %d listed: %q", total, listed, note.Summary)
		}
	}
}
