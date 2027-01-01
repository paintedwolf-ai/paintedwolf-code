package syntaxhealth

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

const (
	maxNamedFiles     = 8
	maxNamedPlaces    = 5
	placeTextMaxRunes = 80
)

// Findings are the facts that a call's result states of its files. It is nil
// when the check found nothing that the call brought in or left in the text it
// changed. quote screens a source line before it is shown.
func (w *Written) Findings(ctx context.Context, quote func(string) string) map[string]any {
	facts := map[string]any{}
	named, left := 0, 0
	var all []map[string][]string
	for _, file := range w.files {
		switch {
		case file.unheld && file.weight != nothingToName:
			left++
		case !file.unheld && file.report.Status != "":
			all = append(all, file.findings(ctx, quote))
		}
	}
	// A file with earlier faults only does not take the place of a new fault.
	onlyEarlier := func(lists map[string][]string) int {
		if len(lists[ageEarlier]) > 0 && len(lists[ageNew])+len(lists[ageUnknown]) == 0 {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(all, func(a, b map[string][]string) int { return onlyEarlier(a) - onlyEarlier(b) })
	for _, lists := range all {
		if len(lists["syntax_found"]) > 0 {
			if named >= maxNamedFiles {
				left++
				continue
			}
			named++
		}
		for name, values := range lists {
			held, _ := facts[name].([]string)
			facts[name] = append(held, values...)
		}
	}
	if left > 0 {
		facts["syntax_files_left_out"] = left
	}
	if len(facts) == 0 {
		return nil
	}
	return facts
}

func (f writtenFile) findings(ctx context.Context, quote func(string) string) map[string][]string {
	if f.report.Failure != nil {
		return map[string][]string{uncheckedFact(f.report.Failure): {f.path}}
	}
	lists := map[string][]string{}
	shown := 0
	for _, place := range f.places(ctx) {
		if shown == maxNamedPlaces {
			lists["syntax_more"] = []string{f.path}
			break
		}
		shown++
		at := fmt.Sprintf("%s:%d:%d", f.path, place.Row, place.Col)
		lists[place.age] = append(lists[place.age], at+lineText(f.after, place.Row, quote))
		if place.Kind == DiagnosticMissing && strings.TrimSpace(place.NodeType) != "" {
			lists["syntax_expected"] = append(lists["syntax_expected"], at+" `"+place.NodeType+"`")
		}
	}
	if shown > 0 {
		lists["syntax_found"] = []string{f.path}
	}
	return lists
}

// uncheckedFact sorts the reasons why a text has no verdict.
func uncheckedFact(failure *tsparse.Failure) string {
	switch failure.Reason {
	case string(gotreesitter.ParseStopTimeout):
		return "syntax_unchecked_time"
	case tsparse.ReasonCanceled, tsparse.ReasonDeadline, string(gotreesitter.ParseStopCancelled):
		return "syntax_unchecked_stopped"
	case string(gotreesitter.ParseStopMemoryBudget), string(gotreesitter.ParseStopIterationLimit),
		string(gotreesitter.ParseStopStackDepthLimit), string(gotreesitter.ParseStopNodeLimit):
		return "syntax_unchecked_limit"
	}
	return "syntax_unchecked_failed"
}

func lineText(text string, row int, quote func(string) string) string {
	for range row - 1 {
		_, rest, ok := strings.Cut(text, "\n")
		if !ok {
			return ""
		}
		text = rest
	}
	line, _, _ := strings.Cut(text, "\n")
	line = strings.TrimSpace(quote(line))
	if line == "" {
		return ""
	}
	fence := "`"
	if strings.Contains(line, "`") {
		fence = "``"
	}
	return " " + fence + runeclamp.Clamp(line, placeTextMaxRunes) + fence
}

// The ages of a fault, each the name of its fact.
const (
	ageNew     = "syntax_new"
	ageEarlier = "syntax_earlier"
	ageUnknown = "syntax_age_unknown"
)

type place struct {
	Diagnostic
	age string
}

// places are the faults worth naming, new ones first: every new one, and an
// older one only where the call changed the text around it.
func (f writtenFile) places(ctx context.Context) []place {
	base := f.base()
	if base.Exists && base.Text == f.after {
		return nil
	}
	age := func(Diagnostic) string { return ageNew }
	change := span{0, len(f.after), len(f.after)}
	switch {
	case base.Unknown:
		age = func(Diagnostic) string { return ageUnknown }
	case base.Exists:
		change = changedSpan(base.Text, f.after)
		before := Analyze(ctx, f.report.Language, f.path, []byte(base.Text), tsparse.Validation)
		if before.Failure != nil {
			age = func(Diagnostic) string { return ageUnknown }
		} else {
			known := knownFaults{text: base.Text, faults: slices.Clone(before.all()), change: change}
			age = func(fault Diagnostic) string {
				switch {
				case known.take(f.after, fault):
					return ageEarlier
				case before.DiagnosticsTruncated && len(before.all()) >= maxCollectedFaults:
					return ageUnknown
				default:
					return ageNew
				}
			}
		}
	}
	var out []place
	for _, fault := range f.report.all() {
		found := place{fault, age(fault)}
		if found.age != ageEarlier || change.touches(f.after, fault) {
			out = append(out, found)
		}
	}
	slices.SortStableFunc(out, func(a, b place) int {
		if (a.age == ageEarlier) != (b.age == ageEarlier) {
			if b.age == ageEarlier {
				return -1
			}
			return 1
		}
		return a.Row - b.Row
	})
	return slices.CompactFunc(out, func(a, b place) bool { return a.Row == b.Row })
}

// span is the one part in which two texts differ: it starts at start in both
// and ends at endBefore and endAfter.
type span struct{ start, endBefore, endAfter int }

func changedSpan(before, after string) span {
	limit := min(len(before), len(after))
	start := 0
	for start < limit && before[start] == after[start] {
		start++
	}
	same := 0
	for same < limit-start && before[len(before)-1-same] == after[len(after)-1-same] {
		same++
	}
	return span{start, len(before) - same, len(after) - same}
}

func (s span) touches(after string, fault Diagnostic) bool {
	first := strings.Count(after[:min(s.start, len(after))], "\n") + 1
	last := strings.Count(after[:min(s.endAfter, len(after))], "\n") + 1
	return fault.Row <= last && max(fault.EndRow, fault.Row) >= first
}

// knownFaults are the faults of the text before the change. Each stands for one
// fault after it.
type knownFaults struct {
	text   string
	faults []Diagnostic
	change span
}

func (k *knownFaults) take(after string, fault Diagnostic) bool {
	inside := fault.StartByte >= k.change.start && fault.StartByte <= k.change.endAfter
	at := slices.IndexFunc(k.faults, func(old Diagnostic) bool {
		if old.Kind != fault.Kind || old.NodeType != fault.NodeType {
			return false
		}
		switch {
		case fault.StartByte <= k.change.start && old.StartByte == fault.StartByte:
			return true
		case fault.StartByte >= k.change.endAfter && old.StartByte-k.change.endBefore == fault.StartByte-k.change.endAfter:
			return true
		}
		return inside && old.StartByte >= k.change.start && old.StartByte <= k.change.endBefore &&
			bytes.Equal(lineAt(k.text, old.StartByte), lineAt(after, fault.StartByte))
	})
	if at < 0 {
		return false
	}
	k.faults = slices.Delete(k.faults, at, at+1)
	return true
}

func lineAt(text string, offset int) []byte {
	offset = min(offset, len(text))
	start := strings.LastIndexByte(text[:offset], '\n') + 1
	line, _, _ := strings.Cut(text[start:], "\n")
	return bytes.TrimSpace([]byte(line))
}
