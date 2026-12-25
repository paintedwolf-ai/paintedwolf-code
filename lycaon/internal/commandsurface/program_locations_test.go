package commandsurface_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
)

func TestExecutionLocationsReachEveryStaticStartOnce(t *testing.T) {
	source := `out=$(echo assign)
echo "$(echo quoted)" > "$(echo target)"
echo ${missing:-$(echo default)}
for item in $(echo items); do echo body; done
case $(echo word) in $(echo pattern)) echo matched;; esac
if $(echo cond); then echo then; else echo else; fi
while $(echo loop); do break; done
helper() { echo $(echo function); }
{ echo grouped; } && ( echo isolated ) | cat
time echo $(echo timed) | cat
echo {$(echo brace),plain}
`
	locations := commandsurface.ExecutionLocations(parseProgram(t, source).Statements)
	texts := make([]string, 0, len(locations))
	ids := map[commandsurface.NodeID]bool{}
	for _, location := range locations {
		if ids[location.ID] {
			t.Fatalf("location %s listed twice", location.ID)
		}
		ids[location.ID] = true
		texts = append(texts, source[location.Span.StartByte:location.Span.EndByte])
	}
	if len(texts) == 0 || texts[0] != "out=$(echo assign)" {
		t.Fatalf("first location = %q, want the first statement", texts)
	}
	for _, want := range []string{
		"$(echo assign)", "echo assign",
		"$(echo quoted)", `> "$(echo target)"`, "$(echo target)", "echo target",
		"$(echo default)", "echo default",
		"$(echo items)", "echo body;",
		"$(echo word)", "$(echo pattern)", "echo matched",
		"$(echo cond)", "echo then;", "echo else;",
		"$(echo loop)", "break;",
		"$(echo function)", "echo function",
		"echo grouped;", "echo isolated", "cat",
		"echo $(echo timed)", "$(echo timed)", "echo timed",
	} {
		if !slices.Contains(texts, want) {
			t.Fatalf("no location for %q in %q", want, texts)
		}
	}
	// Brace alternative nodes retain their containing word's source span.
	count := 0
	for _, text := range texts {
		if text == "{$(echo brace),plain}" {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("brace alternative execution starts = %d, want substitution and statement", count)
	}
	if got := commandsurface.ExecutionLocations(nil); len(got) != 0 {
		t.Fatalf("empty program locations = %v", got)
	}
}

// TestLocationsPointIntoTheSource holds over texts inside texts as well: the
// line and column of a location are those of its first byte.
func TestLocationsPointIntoTheSource(t *testing.T) {
	source := "echo one\ntrap 'echo two; echo three\n  echo $(echo four)' EXIT\ntrap \"trap 'echo five; echo six' 0\" 0\ntrap \"echo \\\"seven\\\"; echo eight\" 0\n"
	texts := map[string]bool{}
	for _, location := range commandsurface.ExecutionLocations(parseProgram(t, source).Statements) {
		span := location.Span
		before := source[:span.StartByte]
		if line, column := 1+strings.Count(before, "\n"), span.StartByte-strings.LastIndex(before, "\n"); span.Line != line || span.Column != column {
			t.Errorf("%q is placed at %d:%d, want %d:%d", source[span.StartByte:span.EndByte], span.Line, span.Column, line, column)
		}
		texts[source[span.StartByte:span.EndByte]] = true
	}
	for _, want := range []string{"echo two;", "echo three", "echo four", "echo five;", "echo six", `"echo \"seven\"; echo eight"`} {
		if !texts[want] {
			t.Errorf("no location for %q in %v", want, texts)
		}
	}
}
