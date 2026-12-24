package commandprogram

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"
)

// heldWords are argument words a live command gives a new text if the program
// is interrupted: the time left, or the exact job a reference stood for.
type heldWords struct {
	unit   string
	fields Fields
	texts  func(now time.Time) []string
}

// HoldDuration marks words that together give a duration ending at until, so
// that an interrupted program resumes with the time left. The returned
// function ends the mark. unit is the suffix of whole seconds in the command's
// syntax.
func (r OperationRequest) HoldDuration(words Fields, until time.Time, unit string) func() {
	return r.Wait.holdDuration(r.Invocation.SourceUnitID, words, until, unit)
}

// HoldTexts marks words that mean texts whichever program runs the command.
func (r OperationRequest) HoldTexts(words Fields, texts []string) func() {
	return r.Wait.hold(&heldWords{unit: r.Invocation.SourceUnitID, fields: words, texts: func(time.Time) []string { return texts }})
}

func (a *ExecutionWait) holdDuration(source string, words Fields, until time.Time, unit string) func() {
	return a.hold(&heldWords{unit: source, fields: words, texts: func(now time.Time) []string {
		texts := make([]string, len(words))
		for i := range texts {
			texts[i] = "0" + unit
		}
		if len(texts) > 0 {
			// Never 0, which turns a timeout off.
			left := max(1, int64(math.Ceil(until.Sub(now).Seconds())))
			texts[0] = strconv.FormatInt(left, 10) + unit
		}
		return texts
	}})
}

func (a *ExecutionWait) hold(entry *heldWords) func() {
	if a == nil || len(entry.fields) == 0 {
		return func() {}
	}
	w := a.set
	w.mu.Lock()
	defer w.mu.Unlock()
	if a.job != "" {
		// A job keeps running after its program is interrupted.
		return func() {}
	}
	w.held = append(w.held, entry)
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.ctx.Err() == nil {
			w.held = slices.DeleteFunc(w.held, func(other *heldWords) bool { return other == entry })
		}
	}
}

func (w *executionWaits) heldWords() []*heldWords {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.held)
}

// restoreState lists the statements that give a new program the directory,
// variables, functions and options the interrupted one had reached.
func (e *evaluation) restoreState(ctx context.Context, root *frame) ([]string, bool) {
	state := root.state
	if len(state.exitTrap) > 0 || len(state.limits.pinned()) > 0 || state.vars.ifsUnset {
		return nil, false
	}
	initial, err := e.rootVariables(ctx)
	if err != nil {
		return nil, false
	}
	defer initial.Close()
	out, ok := e.restoreDirectory(state, initial)
	if !ok {
		return nil, false
	}
	variables, ok := state.vars.restoreFrom(initial)
	if !ok {
		return nil, false
	}
	out = append(out, variables...)
	functions := make([]declaredFunction, 0, len(state.functions))
	for _, function := range state.functions {
		functions = append(functions, function)
	}
	slices.SortFunc(functions, func(a, b declaredFunction) int { return a.decl.Span.StartByte - b.decl.Span.StartByte })
	for _, function := range functions {
		if function.sourceUnit != e.ports.Invocation.SourceUnitID {
			return nil, false
		}
		text := e.ports.Source[function.decl.Span.StartByte:function.decl.Span.EndByte]
		// A here-document's body stands outside its function's own text.
		if strings.Contains(text, "<<") || state.hasJob && (strings.Contains(text, "$!") || strings.Contains(text, "${!")) {
			return nil, false
		}
		out = append(out, text)
	}
	if state.options.errexit {
		out = append(out, "set -e")
	}
	if state.options.nounset {
		out = append(out, "set -u")
	}
	return out, true
}

// restoreDirectory returns to the program's directory by way of the one before
// it, which cd - and OLDPWD still name.
func (e *evaluation) restoreDirectory(state *frameState, initial *Variables) ([]string, bool) {
	if e.directory == "" {
		return nil, true
	}
	if pwd, _ := state.vars.Variable("PWD"); pwd != state.directory {
		return nil, false
	}
	before, had := initial.Variable("OLDPWD")
	previous, has := state.vars.Variable("OLDPWD")
	moved := state.directory != e.directory || had != has || before != previous
	if !moved && !e.ports.DirectoryNamed {
		return nil, true
	}
	var out []string
	for i, directory := range []string{previous, state.directory} {
		if i == 0 && (!moved || previous == e.directory && !e.ports.DirectoryNamed) {
			continue
		}
		quoted, err := syntax.Quote(directory, syntax.LangBash)
		if err != nil || directory == "" {
			return nil, false
		}
		// Without its directory, the remainder would act somewhere else.
		out = append(out, "cd "+quoted+" || exit 1")
	}
	return out, true
}

// restoreFrom lists the assignments that turn initial into v. The directory
// variables follow cd.
func (v *Variables) restoreFrom(initial *Variables) ([]string, bool) {
	names := make([]string, 0, len(v.values))
	for name := range v.values {
		names = append(names, name)
	}
	for name := range initial.values {
		names = append(names, name)
	}
	for name := range v.unsetSecrets {
		names = append(names, name)
	}
	slices.Sort(names)
	var out []string
	for _, name := range slices.Compact(names) {
		if name == "PWD" || name == "OLDPWD" {
			continue
		}
		before, existed := initial.values[name]
		now, kept := v.values[name]
		if !kept {
			out = append(out, "unset "+name)
			continue
		}
		if existed && !now.array && now.set == before.set && now.value == before.value && now.missingFolder == before.missingFolder && now.exported == before.exported {
			continue
		}
		statement, ok := now.assignment(name, before.exported)
		if !ok {
			return nil, false
		}
		out = append(out, statement)
	}
	return out, true
}

func (entry variable) assignment(name string, exported bool) (string, bool) {
	if entry.missingFolder != "" || !entry.set || exported && !entry.exported {
		return "", false
	}
	if entry.array {
		words := make([]string, len(entry.elements))
		for i := range words {
			element, ok := entry.elements[int64(i)]
			if !ok || element.missingFolder != "" {
				return "", false
			}
			quoted, err := syntax.Quote(element.value, syntax.LangBash)
			if err != nil {
				return "", false
			}
			words[i] = quoted
		}
		return name + "=(" + strings.Join(words, " ") + ")", !entry.exported
	}
	quoted, err := syntax.Quote(entry.value, syntax.LangBash)
	if err != nil {
		return "", false
	}
	if entry.exported && !exported {
		return "export " + name + "=" + quoted, true
	}
	return name + "=" + quoted, true
}
