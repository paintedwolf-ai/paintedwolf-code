package commandprogram

import (
	"context"
	"slices"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"
)

// heldWords are argument words that read differently once their command is
// repeated: the time left, or the exact job a reference stood for.
type heldWords struct {
	unit   string
	fields Fields
	texts  []ResumePart
	// until is when the time the first word gives ends, or nil.
	until    func() time.Time
	jobs     bool
	bareWait bool
}

// HoldDuration marks words that together give a duration ending at until, so
// that a resumed program waits for the time left. The returned function ends
// the mark. unit is the suffix of whole seconds in the command's syntax.
func (r OperationRequest) HoldDuration(words Fields, until func() time.Time, unit string) func() {
	return r.Wait.holdDuration(r.Invocation.SourceUnitID, words, until, unit)
}

// HoldCutSleep marks a sleep that ends at until, before the time it asks for.
// Resumed, it ends then too, with the same status.
func (r OperationRequest) HoldCutSleep(until time.Time) func() {
	if len(r.Argv) == 0 {
		return func() {}
	}
	return r.Wait.hold(&heldWords{
		unit:   r.Invocation.SourceUnitID,
		fields: r.Argv[:1],
		texts:  []ResumePart{{Text: "timeout ", Unit: "s sleep"}},
		until:  func() time.Time { return until },
	})
}

// HoldJobs marks words that name the jobs with these handles.
func (r OperationRequest) HoldJobs(words Fields, handles []string) func() {
	texts := make([]ResumePart, len(handles))
	for i, handle := range handles {
		texts[i] = ResumePart{Text: handle}
	}
	return r.Wait.hold(&heldWords{unit: r.Invocation.SourceUnitID, fields: words, texts: texts, jobs: true})
}

// HoldBareWait marks a bare wait command word with the exact job handles it is
// waiting on, preserving bare wait's status-0 semantics when resumed.
func (r OperationRequest) HoldBareWait(waitWord Field, handles []string) func() {
	if len(handles) == 0 {
		return func() {}
	}
	return r.Wait.hold(&heldWords{
		unit:     r.Invocation.SourceUnitID,
		fields:   Fields{waitWord},
		texts:    []ResumePart{{Text: "{ wait " + strings.Join(handles, " ") + " || true; }"}},
		jobs:     true,
		bareWait: true,
	})
}

// HoldRecords marks the command word of a wait on the host's records. They
// outlive this host process, so the same words wait for the same again.
func (r OperationRequest) HoldRecords(word Field) func() {
	return r.Wait.hold(&heldWords{unit: r.Invocation.SourceUnitID, fields: Fields{word}, texts: []ResumePart{{Text: word.Value}}})
}

func (a *ExecutionWait) holdDuration(source string, words Fields, until func() time.Time, unit string) func() {
	texts := make([]ResumePart, len(words))
	for i := range texts {
		texts[i] = ResumePart{Text: "0" + unit}
	}
	if len(texts) > 0 {
		texts[0] = ResumePart{Unit: unit}
	}
	return a.hold(&heldWords{unit: source, fields: words, texts: texts, until: until})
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

// parts restates the words as of now.
func (h *heldWords) parts() []ResumePart {
	parts := slices.Clone(h.texts)
	if h.until != nil && len(parts) > 0 {
		parts[0].Until = h.until()
	}
	return parts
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
	if len(state.exitTrap.statements) > 0 || len(state.limits.pinned()) > 0 || state.vars.ifsUnset {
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
		if strings.Contains(text, "<<") {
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
	if !moved {
		return nil, true
	}
	if !has {
		return nil, false
	}
	var out []string
	for i, directory := range []string{previous, state.directory} {
		if i == 0 && previous == e.directory {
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
