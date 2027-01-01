package syntaxhealth

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

const (
	soundGo  = "package p\n\nfunc a() {}\n\nfunc b() {}\n"
	brokenA  = "package p\n\nfunc a( {}\n\nfunc b() {}\n"
	brokenAB = "package p\n\nfunc a( {}\n\nfunc b( {}\n"
	// besideA changes the line of the older fault.
	besideA  = "package p\n\nfunc a( {} // note\n\nfunc b() {}\n"
	brokenPy = "def f(:\n    pass\n"
)

// What a call's result says follows from what the call left, whatever it did
// on the way there.
func TestFindingsDescribeWhatACallLeft(t *testing.T) {
	had := func(text string) Before { return Before{Text: text, Exists: true} }
	type record = func(*Written)
	wrote := func(path string, before Before, after string) record {
		return func(w *Written) { w.Merge(Check(t.Context(), path, before, after)) }
	}
	moved := func(from, to, text string, replaced Before) record {
		return func(w *Written) { w.Merge(CheckMove(t.Context(), from, to, had(text), replaced)) }
	}
	folder := func(from, to string) record { return func(w *Written) { w.Moved(from, to) } }
	gone := func(path string) record { return func(w *Written) { w.Gone(path) } }
	for name, tc := range map[string]struct {
		steps []record
		want  map[string]string
	}{
		"sound":                     {[]record{wrote("a.go", had(brokenA), soundGo)}, nil},
		"new file":                  {[]record{wrote("a.go", Before{}, brokenA)}, map[string]string{"syntax_new": "a.go:3"}},
		"sound before":              {[]record{wrote("a.go", had(soundGo), brokenA)}, map[string]string{"syntax_new": "a.go:3"}},
		"older fault elsewhere":     {[]record{wrote("a.go", had(brokenA), brokenA+"\n// note\n")}, nil},
		"older fault in the change": {[]record{wrote("a.go", had(brokenA), strings.Replace(brokenA, "a( {}", "a( { }", 1))}, map[string]string{"syntax_found": "a.go"}},
		"one older, one new":        {[]record{wrote("a.go", had(brokenA), brokenAB)}, map[string]string{"syntax_new": "a.go:5"}},
		"older text not readable":   {[]record{wrote("a.go", Before{Unknown: true}, brokenA)}, map[string]string{"syntax_age_unknown": "a.go:3"}},
		"same text":                 {[]record{wrote("a.go", had(brokenA), brokenA)}, nil},
		"repaired later":            {[]record{wrote("a.go", had(soundGo), brokenA), wrote("a.go", had(brokenA), soundGo)}, nil},
		"second write keeps it":     {[]record{wrote("a.go", had(soundGo), brokenA), wrote("b.go", Before{}, soundGo), wrote("a.go", had(brokenA), brokenA+"// note\n")}, map[string]string{"syntax_new": "a.go:3"}},
		"removed later":             {[]record{wrote("a.go", Before{}, brokenA), gone("a.go")}, nil},
		"folder removed later":      {[]record{wrote("d/a.go", Before{}, brokenA), gone("d")}, nil},
		"moved later":               {[]record{wrote("a.go", Before{}, brokenA), moved("a.go", "b.go", brokenA, Before{})}, map[string]string{"syntax_new": "b.go:3"}},
		"folder moved later":        {[]record{wrote("d/a.go", Before{}, brokenA), folder("d", "e")}, map[string]string{"syntax_new": "e/a.go:3"}},
		"moved to a source name":    {[]record{wrote("a.go.tmp", Before{}, brokenA), moved("a.go.tmp", "a.go", brokenA, Before{})}, map[string]string{"syntax_new": "a.go:3"}},
		"moved to another language": {[]record{wrote("a.go", had(soundGo), brokenA), moved("a.go", "a.txt", brokenA, Before{})}, nil},
		"replaced by a move":        {[]record{wrote("a.go", Before{}, brokenA), moved("b.go", "a.go", soundGo, had(brokenA))}, nil},
		"its own fault replaced":    {[]record{wrote("a.go", had(soundGo), brokenA), moved("b.go", "a.go", brokenA, had(brokenA))}, map[string]string{"syntax_new": "a.go:3"}},
		"replaced, older fault":     {[]record{moved("b.tmp", "a.go", brokenA, had(brokenA))}, nil},
		"away and back":             {[]record{moved("a.go", "a.txt", brokenA, Before{}), moved("a.txt", "a.go", brokenA, Before{})}, nil},
		"edited, away and back":     {[]record{wrote("a.go", had(brokenA), besideA), moved("a.go", "a.txt", besideA, Before{}), moved("a.txt", "a.go", besideA, Before{})}, map[string]string{"syntax_earlier": "a.go:3"}},
		"away, edited and back":     {[]record{moved("a.go", "a.txt", brokenA, Before{}), wrote("a.txt", had(brokenA), besideA), moved("a.txt", "a.go", besideA, Before{})}, map[string]string{"syntax_earlier": "a.go:3"}},
		"back in another language":  {[]record{moved("a.go", "a.py", brokenA, Before{}), moved("a.py", "a.go", brokenA, Before{})}, nil},
		"new, away and back":        {[]record{wrote("a.go", had(soundGo), brokenA), moved("a.go", "a.txt", brokenA, Before{}), moved("a.txt", "a.go", brokenA, Before{})}, map[string]string{"syntax_new": "a.go:3"}},
		"notes named as source":     {[]record{moved("a.txt", "a.go", brokenA, Before{}), moved("a.go", "a.txt", brokenA, Before{}), moved("a.txt", "b.go", brokenA, Before{})}, map[string]string{"syntax_new": "b.go:3"}},
		"script without extension":  {[]record{wrote("run", Before{}, "#!/usr/bin/env python3\n"+brokenPy)}, map[string]string{"syntax_new": "run:2"}},
		"HTML with bare ampersands": {[]record{wrote("a.html", Before{}, "<!doctype html><html><body><p>One & two & three</p></body></html>\n")}, nil},
		"HTML with an open quote":   {[]record{wrote("a.html", Before{}, "<!doctype html><html><body></body></html>\n<p class=\"broken>")}, map[string]string{"syntax_found": "a.html"}},
		"no parser":                 {[]record{wrote("notes.txt", Before{}, brokenA)}, nil},
		"unknown type":              {[]record{wrote("a.unknown", Before{}, brokenA)}, nil},
		"binary":                    {[]record{wrote("a.bin", Before{}, "\x00\x01func (")}, nil},
		"no parser beside a fault":  {[]record{wrote("notes.txt", Before{}, brokenA), wrote("a.py", Before{}, brokenPy)}, map[string]string{"syntax_found": "a.py"}},
	} {
		t.Run(name, func(t *testing.T) {
			// Parts of a call report alone and are joined in order.
			var whole, joined Written
			for _, step := range tc.steps {
				step(&whole)
				var part Written
				step(&part)
				joined.Merge(part)
			}
			for form, written := range map[string]*Written{"whole": &whole, "joined": &joined} {
				facts := written.Findings(t.Context(), strings.Clone)
				if len(tc.want) == 0 && facts != nil {
					t.Errorf("%s: findings = %v, want none", form, facts)
				}
				for fact, prefix := range tc.want {
					values, _ := facts[fact].([]string)
					if len(values) != 1 || !strings.HasPrefix(values[0], prefix) {
						t.Errorf("%s: %s = %q, want one at %s; all: %v", form, fact, values, prefix, facts)
					}
				}
				for _, value := range slices.Collect(maps.Values(facts)) {
					if strings.Contains(fmt.Sprint(value), "notes.txt") {
						t.Errorf("%s: a file without a parser is named: %v", form, facts)
					}
				}
			}
		})
	}
}

func TestFindingsAreBoundedAndCountTheRest(t *testing.T) {
	var written Written
	const files = maxHeldFiles + 3
	for i := range files {
		written.Merge(Check(t.Context(), fmt.Sprintf("f%02d.go", i), Before{}, "package p\n"+strings.Repeat("\nfunc a( {}\n", 2*maxNamedPlaces)))
	}
	facts := written.Findings(t.Context(), strings.Clone)
	found, _ := facts["syntax_found"].([]string)
	if len(found) != maxNamedFiles || facts["syntax_files_left_out"] != files-maxNamedFiles {
		t.Fatalf("named %d files, left out %v of %d", len(found), facts["syntax_files_left_out"], files)
	}
	if places, _ := facts["syntax_new"].([]string); len(places) > maxNamedFiles*maxNamedPlaces {
		t.Fatalf("%d places named", len(places))
	}
}

func TestAnUncheckedFileIsNotCalledFaulty(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var written Written
	written.Merge(Check(ctx, "a.go", Before{}, soundGo))
	facts := written.Findings(t.Context(), strings.Clone)
	if got, _ := facts["syntax_unchecked_stopped"].([]string); !slices.Equal(got, []string{"a.go"}) || facts["syntax_found"] != nil {
		t.Fatalf("findings = %v", facts)
	}
}

func TestShownLinesAreScreened(t *testing.T) {
	var written Written
	written.Merge(Check(t.Context(), "a.go", Before{}, brokenA))
	facts := written.Findings(t.Context(), func(string) string { return "screened" })
	if got := fmt.Sprint(facts); strings.Contains(got, "func a(") || !strings.Contains(got, "screened") {
		t.Fatalf("findings = %v", facts)
	}
}

// Each reason for an unchecked text is told apart, so that the end of a call is
// not taken for a slow check.
func TestReasonsForAnUncheckedText(t *testing.T) {
	for reason, want := range map[string]string{
		string(gotreesitter.ParseStopTimeout): "syntax_unchecked_time", tsparse.ReasonCanceled: "syntax_unchecked_stopped",
		tsparse.ReasonDeadline: "syntax_unchecked_stopped", string(gotreesitter.ParseStopCancelled): "syntax_unchecked_stopped",
		string(gotreesitter.ParseStopMemoryBudget): "syntax_unchecked_limit", string(gotreesitter.ParseStopNodeLimit): "syntax_unchecked_limit",
		tsparse.ReasonPanic: "syntax_unchecked_failed", tsparse.ReasonParserError: "syntax_unchecked_failed",
	} {
		got := unchecked("a.go", &tsparse.Failure{Reason: reason}).facts()
		if _, told := got[want]; !told || len(got) != 1 {
			t.Errorf("%q: %v, want %s", reason, got, want)
		}
	}
}

// Files that are repaired, removed or as faulty as before do not use up the
// bound, and are never counted as left out.
func TestOnlyFilesWithAFindingAreLeftOut(t *testing.T) {
	older := Before{Text: brokenA, Exists: true}
	for name, each := range map[string]func(*Written, string){
		"repaired": func(w *Written, path string) {
			w.Merge(Check(t.Context(), path, Before{}, brokenA))
			w.Merge(Check(t.Context(), "other.txt", Before{}, ""))
			w.Merge(Check(t.Context(), path, older, soundGo))
		},
		"removed": func(w *Written, path string) {
			w.Merge(Check(t.Context(), path, Before{}, brokenA))
			w.Gone(path)
		},
		"older": func(w *Written, path string) {
			w.Merge(Check(t.Context(), path, older, brokenA+"// note\n"))
		},
	} {
		var written Written
		for i := range maxHeldFiles + 3 {
			each(&written, fmt.Sprintf("f%02d.go", i))
		}
		if facts := written.Findings(t.Context(), strings.Clone); facts != nil {
			t.Errorf("%s: findings = %v, want none", name, facts)
		}
		// A step of its own breaks a file, and a later one edits it elsewhere.
		var first, later Written
		first.Merge(Check(t.Context(), "first.go", Before{}, brokenA))
		first.Merge(written)
		for i := range maxHeldFiles + 3 {
			each(&first, fmt.Sprintf("g%02d.go", i))
		}
		later.Merge(Check(t.Context(), "first.go", older, brokenA+"// note\n"))
		later.Merge(Check(t.Context(), "last.go", Before{}, brokenA))
		first.Merge(later)
		facts := first.Findings(t.Context(), strings.Clone)
		found, _ := facts["syntax_found"].([]string)
		if !slices.Equal(found, []string{"first.go", "last.go"}) || facts["syntax_files_left_out"] != nil {
			t.Errorf("%s: findings = %v, want the first and the last file", name, facts)
		}
	}
}

// A file that was repaired or removed leaves no text behind.
func TestARepairedFileHoldsNothing(t *testing.T) {
	var written Written
	for i := range 1000 {
		path := fmt.Sprintf("f%03d.go", i)
		written.Merge(Check(t.Context(), path, Before{Text: brokenA, Exists: true}, brokenAB))
		if i%2 == 0 {
			written.Merge(Check(t.Context(), path, Before{Text: brokenAB, Exists: true}, soundGo))
		} else {
			written.Gone(path)
		}
	}
	if len(written.files) != 0 {
		t.Fatalf("%d files are held", len(written.files))
	}
}

// A file whose texts were dropped stays counted until it is repaired.
func TestACountedFileStaysCounted(t *testing.T) {
	var written Written
	for i := range maxHeldFiles {
		written.Merge(Check(t.Context(), fmt.Sprintf("f%02d.go", i), Before{}, brokenA))
	}
	for _, step := range []struct {
		before Before
		after  string
		want   int
	}{
		{Before{}, brokenA, 1},
		{Before{Text: brokenA, Exists: true}, brokenA + "// note\n", 1},
		{Before{Text: brokenA, Exists: true}, soundGo, 0},
	} {
		written.Merge(Check(t.Context(), "x.go", step.before, step.after))
		written.Merge(Check(t.Context(), "other.go", Before{}, soundGo))
		facts := written.Findings(t.Context(), strings.Clone)
		if got := facts["syntax_files_left_out"]; got != maxHeldFiles-maxNamedFiles+step.want {
			t.Errorf("after %q: %v left out, want %d", step.after, got, maxHeldFiles-maxNamedFiles+step.want)
		}
	}
}

// Files with earlier faults only never keep a new fault from being named.
func TestNewFaultsAreNamedFirst(t *testing.T) {
	for _, older := range []int{maxNamedFiles, maxHeldFiles} {
		var written Written
		for i := range older {
			written.Merge(Check(t.Context(), fmt.Sprintf("f%02d.go", i), Before{Text: brokenA, Exists: true}, besideA))
		}
		written.Merge(Check(t.Context(), "new.go", Before{}, brokenA))
		facts := written.Findings(t.Context(), strings.Clone)
		if found, _ := facts["syntax_found"].([]string); len(found) != maxNamedFiles || found[0] != "new.go" || facts["syntax_files_left_out"] != older+1-maxNamedFiles {
			t.Errorf("%d older: %v", older, facts)
		}
	}
}
