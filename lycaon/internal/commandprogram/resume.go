package commandprogram

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ResumeGap is why an interrupted program has no resume command.
type ResumeGap string

const (
	// ResumeGapPosition is an interruption inside a compound command whose
	// remainder has no command of its own.
	ResumeGapPosition ResumeGap = "inside_compound_command"
	// ResumeGapWordForm is a live wait whose word cannot be restated cleanly
	// (for example, a mixed multi-field expansion or an attached option variable).
	ResumeGapWordForm ResumeGap = "word_cannot_be_restated"
	// ResumeGapEffects is an interrupted command that may already have changed
	// something, so running it again could repeat the change.
	ResumeGapEffects ResumeGap = "command_had_effects"
	// ResumeGapState is shell state the remainder may read and no command restores.
	ResumeGapState ResumeGap = "shell_state"
	// ResumeGapSource is a remainder that means something else on its own, such
	// as one an earlier here-document reaches into.
	ResumeGapSource ResumeGap = "source_form"
	ResumeGapLength ResumeGap = "too_long"
	// ResumeGapWithheld is a command that holds text the host may not show.
	ResumeGapWithheld ResumeGap = "withheld"
	// ResumeGapJobs is a remainder that needs jobs a restart ended.
	ResumeGapJobs ResumeGap = "jobs_ended"
	// ResumeGapProgress is a program that went on after its last recorded wait.
	ResumeGapProgress ResumeGap = "went_on_after_wait"
)

// Resume is the command that continues an interrupted program: the command it
// waited at, with the time left, and everything after it. Exactly one field is
// set.
type Resume struct {
	Command     string    `json:"command,omitempty"`
	Unavailable ResumeGap `json:"unavailable,omitempty"`
}

// ResumePlan is a resume command whose durations are kept as the moments they
// end, so that it can be stated at any later time.
type ResumePlan struct {
	Parts []ResumePart `json:"parts,omitempty"`
	// Jobs reports a command that names jobs of this host process.
	Jobs        bool      `json:"jobs,omitempty"`
	Unavailable ResumeGap `json:"unavailable,omitempty"`
}

// ResumePart is literal text, or the whole seconds left until Until with Unit
// after them.
type ResumePart struct {
	Text  string    `json:"text,omitempty"`
	Until time.Time `json:"until,omitzero"`
	Unit  string    `json:"unit,omitempty"`
}

// At states the plan as of now.
func (p ResumePlan) At(now time.Time) *Resume {
	if p.Unavailable != "" {
		return &Resume{Unavailable: p.Unavailable}
	}
	return &Resume{Command: renderParts(p.Parts, now)}
}

func renderParts(parts []ResumePart, now time.Time) string {
	var out strings.Builder
	for _, part := range parts {
		out.WriteString(part.Text)
		if !part.Until.IsZero() {
			// Never 0, which turns a timeout off.
			out.WriteString(strconv.FormatInt(max(1, int64(math.Ceil(part.Until.Sub(now).Seconds()))), 10) + part.Unit)
		}
	}
	return out.String()
}

// maximumResumeBytes keeps the command short enough to deliver whole beside
// the program's output.
const maximumResumeBytes = 4 << 10

// resumePoint is the root command a program is at, and the shell state that
// command started with. Root commands are the operands of the submitted list's
// ; && and ||; anything nested belongs to the root command that contains it.
type resumePoint struct {
	statement commandsurface.Statement
	changes   int
	directory string
	options   shellOptions
}

// isRootList reports a statement that only joins root commands.
func isRootList(s commandsurface.Statement) (commandsurface.BinaryCommand, bool) {
	binary, ok := s.Command.(commandsurface.BinaryCommand)
	return binary, ok && binary.Operator != "|" && !s.Negated && !s.Background && len(s.Redirects) == 0
}

// atRootCommand records s as the program's position. It returns the frame that
// runs s and the function that leaves it; an interrupted command stays.
func (f *frame) atRootCommand(s commandsurface.Statement) (*frame, func()) {
	_, list := isRootList(s)
	if _, stopped := f.state.latch.Stop(); list || stopped {
		return f, func() {}
	}
	inner := *f
	inner.resumable = false
	e, state := f.e, f.state
	e.position = &resumePoint{statement: s, changes: state.vars.changes, directory: state.directory, options: state.options}
	return &inner, func() {
		if _, stopped := state.latch.Stop(); !stopped {
			e.position = nil
		}
	}
}

// resume states how to continue an interrupted program.
func (e *evaluation) resume(ctx context.Context, root *frame, plan commandsurface.ProgramSnapshot) *Resume {
	stop, stopped := root.state.latch.Stop()
	if !stopped || stop.Kind != StopInterrupted || e.ports.Source == "" {
		return nil
	}
	return e.planResume(ctx, root, plan, e.waits.heldWords()).At(e.clock().Now())
}

// planResume writes the command that continues the program from the root
// command it is at, or why there is none. The program must not be running.
func (e *evaluation) planResume(ctx context.Context, root *frame, plan commandsurface.ProgramSnapshot, held []*heldWords) ResumePlan {
	//nolint:contextcheck // An interrupted program still states how to continue.
	parts, jobs, gap := e.resumeParts(context.WithoutCancel(ctx), root, plan, held)
	if gap != "" {
		return ResumePlan{Unavailable: gap}
	}
	return ResumePlan{Parts: parts, Jobs: jobs}
}

func (e *evaluation) resumeParts(ctx context.Context, root *frame, plan commandsurface.ProgramSnapshot, held []*heldWords) ([]ResumePart, bool, ResumeGap) {
	if e.position == nil {
		return nil, false, ResumeGapPosition
	}
	tail, release := e.parseTail(ctx, plan)
	defer release()
	if tail == nil {
		return nil, false, ResumeGapSource
	}
	edits, prelude, gap := e.resumeWait(root, tail, held)
	if gap != "" {
		return nil, false, gap
	}
	jobs, usesJobs, gap := e.resumeJobs(root, tail, edits, held)
	if gap != "" {
		return nil, false, gap
	}
	statements, ok := e.restoreState(ctx, root)
	if !ok {
		return nil, false, ResumeGapState
	}
	var parts []ResumePart
	for _, statement := range statements {
		parts = append(parts, ResumePart{Text: statement + "; "})
	}
	parts = append(parts, prelude...)
	edited, ok := applyEdits(strings.TrimRight(tail.source, " \t\r\n"), append(edits, jobs...))
	if !ok {
		return nil, false, ResumeGapWordForm
	}
	parts = append(parts, edited...)
	command := renderParts(parts, e.clock().Now())
	switch {
	case len(command) > maximumResumeBytes:
		return nil, false, ResumeGapLength
	case toolcontract.SecretReferenceTokenPattern.MatchString(command):
		return nil, false, ResumeGapWithheld
	}
	parsed, err := commandsurface.ParseAdmitted(ctx, e.ports.Memory, []byte(command), commandsurface.ParseOptions{SourceName: e.programName})
	if err != nil {
		return nil, false, ResumeGapSource
	}
	_ = parsed.Close()
	return parts, usesJobs, ""
}

// programTail is the submitted source from the interrupted command on, parsed
// by itself. Spans in it start at that command.
type programTail struct {
	start    int
	source   string
	commands []rootCommand
}

type rootCommand struct {
	statement       commandsurface.Statement
	connector, text string
}

// parseTail parses the source from the interrupted command on. It is nil unless
// that text holds the same commands and connectors by itself as it does within
// the program.
func (e *evaluation) parseTail(ctx context.Context, plan commandsurface.ProgramSnapshot) (*programTail, func()) {
	tail := &programTail{start: e.position.statement.Span.StartByte}
	if tail.start >= len(e.ports.Source) {
		return nil, func() {}
	}
	tail.source = e.ports.Source[tail.start:]
	parsed, err := commandsurface.ParseAdmitted(ctx, e.ports.Memory, []byte(tail.source), commandsurface.ParseOptions{SourceName: e.programName})
	if err != nil {
		return nil, func() {}
	}
	defer func() { _ = parsed.Close() }()
	lease, err := parsed.SnapshotWithMemory(ctx, e.ports.Memory)
	if err != nil {
		return nil, func() {}
	}
	release := func() { _ = lease.Close() }
	tail.commands = rootCommands(lease.Plan.Statements, tail.source)
	whole := rootCommands(plan.Statements, e.ports.Source)
	first := slices.IndexFunc(whole, func(c rootCommand) bool { return c.statement.Span.StartByte == tail.start })
	if first < 0 || !slices.EqualFunc(whole[first:], tail.commands, func(a, b rootCommand) bool {
		start := b.statement.Span.StartByte
		return a.statement.Span.StartByte-tail.start == start && a.text == b.text && (start == 0 || a.connector == b.connector)
	}) {
		return nil, release
	}
	return tail, release
}

// rootCommands lists a program's root commands in order, each with the
// connector before it.
func rootCommands(statements []commandsurface.Statement, source string) []rootCommand {
	var out []rootCommand
	var add func(commandsurface.Statement, string)
	add = func(s commandsurface.Statement, connector string) {
		if binary, ok := isRootList(s); ok {
			add(binary.Left, connector)
			add(binary.Right, binary.Operator)
			return
		}
		out = append(out, rootCommand{statement: s, connector: connector, text: source[s.Span.StartByte:s.Span.EndByte]})
	}
	for _, s := range statements {
		add(s, ";")
	}
	return out
}

// resumeWait restates the interrupted command so that running it again waits
// only for what was left. prelude is the rest of a sleep a loop was in.
func (e *evaluation) resumeWait(root *frame, tail *programTail, held []*heldWords) (edits []sourceEdit, prelude []ResumePart, gap ResumeGap) {
	at := tail.commands[0]
	if strings.Contains(at.text, "$?") || strings.Contains(at.text, "${?") || strings.Contains(at.text, "PIPESTATUS") {
		return nil, nil, ResumeGapState
	}
	if loop, ok := at.statement.Command.(commandsurface.WhileLoop); ok {
		sleep, ok := e.resumeLoop(loop, tail, held)
		if !ok {
			return nil, nil, ResumeGapPosition
		}
		prelude = append(prelude, ResumePart{Text: "sleep"})
		for _, part := range sleep.texts {
			prelude = append(prelude, ResumePart{Text: " "}, part)
		}
		return nil, append(prelude, ResumePart{Text: "; "}), ""
	}
	switch at.statement.Command.(type) {
	case commandsurface.SimpleCommand, commandsurface.BinaryCommand, commandsurface.TimedCommand, commandsurface.TestExpression:
	default:
		return nil, nil, ResumeGapPosition
	}
	if e.hadEffects(e.position.statement.Span) {
		return nil, nil, ResumeGapEffects
	}
	if root.state.vars.changes != e.position.changes || root.state.directory != e.position.directory || root.state.options != e.position.options {
		return nil, nil, ResumeGapState
	}
	words := onceRunWords(at.statement)
	restated, gap := e.restateAll(held, at.statement, tail, words)
	if gap != "" {
		return nil, nil, gap
	}
	return restated, nil, ""
}

// resumeLoop finds the sleep that ends the body of the interrupted loop. From
// there the loop continues exactly by testing its condition again; anywhere
// else, starting it over would run part of its body twice.
func (e *evaluation) resumeLoop(loop commandsurface.WhileLoop, tail *programTail, held []*heldWords) (*heldWords, bool) {
	if len(tail.commands[0].statement.Redirects) > 0 || len(loop.Body) == 0 || len(held) != 1 {
		return nil, false
	}
	last := loop.Body[len(loop.Body)-1]
	command, simple := last.Command.(commandsurface.SimpleCommand)
	if !simple || last.Negated || last.Background || len(command.Words) == 0 || len(command.Assignments) > 0 {
		return nil, false
	}
	if name, literal := commandsurface.StaticWordText(command.Words[0]); !literal || name != "sleep" {
		return nil, false
	}
	_, gap := e.restateAll(held, last, tail, command.Words[1:])
	return held[0], gap == ""
}

// restateAll turns the new texts of all live held words into source edits.
// A source word is replaced only if every field it expanded to is accounted
// for across all holds together without duplication.
func (e *evaluation) restateAll(held []*heldWords, stmt commandsurface.Statement, tail *programTail, words []commandsurface.DeferredWord) ([]sourceEdit, ResumeGap) {
	type wordSlot struct {
		option string
		text   ResumePart
	}
	type wordGroup struct {
		count int
		slots map[int]wordSlot
	}
	groups := make(map[toolcontract.SourceSpan]*wordGroup)
	var order []toolcontract.SourceSpan
	for _, entry := range held {
		if entry.unit != e.ports.Invocation.SourceUnitID {
			return nil, ResumeGapPosition
		}
		if entry.bareWait {
			simple, ok := stmt.Command.(commandsurface.SimpleCommand)
			if !ok || stmt.Negated || stmt.Background || len(stmt.Redirects) > 0 || len(simple.Words) != 1 || len(simple.Assignments) > 0 {
				return nil, ResumeGapState
			}
		}
		for i, field := range entry.fields {
			span := field.Span
			span.StartByte -= tail.start
			span.EndByte -= tail.start
			at := slices.IndexFunc(words, func(word commandsurface.DeferredWord) bool {
				return word.Span.StartByte == span.StartByte && word.Span.EndByte == span.EndByte
			})
			if at < 0 {
				return nil, ResumeGapPosition
			}
			option, ok := attachedOption(words[at], field.Value)
			if !ok {
				return nil, ResumeGapWordForm
			}
			count, idx := field.wordCount, field.wordIndex
			if count <= 0 {
				count, idx = 1, 0
			}
			if idx < 0 || idx >= count {
				return nil, ResumeGapWordForm
			}
			g, exists := groups[span]
			if !exists {
				g = &wordGroup{count: count, slots: make(map[int]wordSlot, count)}
				groups[span] = g
				order = append(order, span)
			} else if g.count != count {
				return nil, ResumeGapWordForm
			}
			if _, dup := g.slots[idx]; dup {
				return nil, ResumeGapWordForm
			}
			g.slots[idx] = wordSlot{option: option, text: entry.texts[i]}
		}
	}
	edits := make([]sourceEdit, 0, len(order))
	for _, span := range order {
		g := groups[span]
		if len(g.slots) != g.count {
			return nil, ResumeGapWordForm
		}
		var parts []ResumePart
		for idx := range g.count {
			slot, ok := g.slots[idx]
			if !ok {
				return nil, ResumeGapWordForm
			}
			prefix := slot.option
			if idx > 0 {
				prefix = " " + prefix
			}
			parts = append(parts, ResumePart{Text: prefix}, slot.text)
		}
		edits = append(edits, sourceEdit{span: span, parts: parts})
	}
	return edits, ""
}

// attachedOption is the option a word gives together with its value, as in -t5.
func attachedOption(word commandsurface.DeferredWord, value string) (string, bool) {
	if text, literal := commandsurface.StaticWordText(word); literal {
		option, ok := strings.CutSuffix(text, value)
		return option, ok
	}
	literal, ok := word.Parts[0].(commandsurface.LiteralPart)
	return "", !ok || !strings.HasPrefix(literal.Value, "-")
}

// onceRunWords lists the words of the commands s runs at most once and with
// nothing of s before them.
func onceRunWords(s commandsurface.Statement) []commandsurface.DeferredWord {
	var out []commandsurface.DeferredWord
	var statement func(commandsurface.Statement)
	var parts func([]commandsurface.WordNode)
	parts = func(nodes []commandsurface.WordNode) {
		for _, node := range nodes {
			switch node := node.(type) {
			case commandsurface.DoubleQuotedPart:
				parts(node.Parts)
			case commandsurface.SubstitutionPart:
				if len(node.Statements) == 1 {
					statement(node.Statements[0])
				}
			}
		}
	}
	statement = func(s commandsurface.Statement) {
		switch command := s.Command.(type) {
		case commandsurface.SimpleCommand:
			for _, assignment := range command.Assignments {
				parts(assignment.Value.Parts)
			}
			for _, word := range command.Words {
				parts(word.Parts)
			}
			out = append(out, command.Words...)
		case commandsurface.BinaryCommand:
			if command.Operator == "|" {
				statement(command.Left)
				statement(command.Right)
			}
		case commandsurface.TimedCommand:
			if len(command.Pipeline) == 1 {
				statement(command.Pipeline[0])
			}
		}
	}
	statement(s)
	return out
}

// resumeJobs names the jobs the program started wherever the remainder reaches
// them through the program itself: by $! and by a wait without operands.
// usesJobs reports whether the plan depends on jobs (either held by the live
// wait, including jobs from an earlier call, or started by this program and
// reachable by the remainder).
func (e *evaluation) resumeJobs(root *frame, tail *programTail, restated []sourceEdit, held []*heldWords) ([]sourceEdit, bool, ResumeGap) {
	heldJobs := slices.ContainsFunc(held, func(entry *heldWords) bool { return entry.jobs })
	if !root.state.hasJob {
		return nil, heldJobs, ""
	}
	e.mu.Lock()
	jobs := slices.Clone(e.jobs)
	e.mu.Unlock()
	if !plainToken(root.state.lastJob) || slices.ContainsFunc(jobs, func(job string) bool { return !plainToken(job) }) {
		return nil, false, ResumeGapState
	}
	const (
		jobNone = iota
		jobCertain
		jobUncertain
	)
	var edits []sourceEdit
	jobState := jobNone
	for cmdIdx, command := range tail.commands {
		certain, possible, opaque := statementStartsJob(command.statement)
		if opaque {
			// eval and source parse their body at runtime, so the parsed form cannot show jobs or $!.
			return nil, false, ResumeGapState
		}
		// Only a & directly in the list or in braces reached by ; alone is certain.
		if cmdIdx > 0 && command.connector != ";" {
			certain = false
		}
		before, lastJob, unresolved := len(edits), 0, false
		commandsurface.WalkSimpleCommands([]commandsurface.Statement{command.statement}, func(simple commandsurface.SimpleCommand) {
			for i, word := range simple.Words {
				for _, span := range lastJobSpans(word.Parts) {
					lastJob++
					if !slices.ContainsFunc(restated, func(edit sourceEdit) bool { return within(edit.span, span) }) {
						edits = append(edits, sourceEdit{span: span, parts: []ResumePart{{Text: root.state.lastJob}}})
					}
				}
				if name, literal := commandsurface.StaticWordText(word); !literal || name != "wait" || waitNamesJob(simple.Words[i+1:]) {
					continue
				}
				if slices.ContainsFunc(restated, func(edit sourceEdit) bool { return within(edit.span, word.Span) }) {
					continue
				}
				if len(simple.Words) > 1 || len(simple.Assignments) > 0 {
					unresolved = true
					continue
				}
				// A wait without operands is status 0 whatever its jobs returned.
				edits = append(edits, sourceEdit{span: word.Span, parts: []ResumePart{{Text: "{ wait " + strings.Join(jobs, " ") + " || true; }"}}})
				unresolved = unresolved || jobState != jobNone || possible
			}
		})
		reads := countLastJobReads(command.statement)
		if reads > 0 {
			switch {
			case possible || jobState == jobUncertain:
				return nil, false, ResumeGapState
			case jobState == jobCertain:
				// $! is a job the remainder certainly started itself.
				edits = edits[:before]
			case reads > lastJob:
				return nil, false, ResumeGapState
			}
		}
		if unresolved {
			return nil, false, ResumeGapState
		}
		if certain {
			jobState = jobCertain
		} else if possible && jobState == jobNone {
			jobState = jobUncertain
		}
	}
	usesJobs := heldJobs || len(edits) > 0 || remainderActsOnJobs(root, tail)
	return edits, usesJobs, ""
}

// statementStartsJob inspects the parsed statement tree for background jobs.
// certain is true only when s unconditionally starts a background job directly
// or in a non-isolated { ... } group reached by ; alone; possible is true when
// any nested statement (subshell, group, loop, branch, substitution) has
// Background; opaque is true for eval/source whose body is not visible in the
// parsed form.
func statementStartsJob(s commandsurface.Statement) (certain, possible, opaque bool) {
	certain = statementCertainlyStartsJob(s)
	commandsurface.WalkStatements([]commandsurface.Statement{s}, func(stmt commandsurface.Statement) {
		if stmt.Background {
			possible = true
		}
	})
	commandsurface.WalkSimpleCommands([]commandsurface.Statement{s}, func(simple commandsurface.SimpleCommand) {
		if len(simple.Words) == 0 {
			return
		}
		if name, literal := commandsurface.StaticWordText(simple.Words[0]); literal && (name == "eval" || name == "source") {
			opaque = true
		}
	})
	return certain, possible, opaque
}

func statementCertainlyStartsJob(s commandsurface.Statement) bool {
	if s.Background {
		return true
	}
	if group, ok := s.Command.(commandsurface.StatementGroup); ok && !group.Isolated {
		for _, inner := range group.Statements {
			if statementCertainlyStartsJob(inner) {
				return true
			}
		}
	}
	return false
}

// countLastJobReads counts $! parameter references anywhere in the parsed statement.
func countLastJobReads(s commandsurface.Statement) int {
	reads := 0
	commandsurface.WalkWordNodes([]commandsurface.Statement{s}, func(node commandsurface.WordNode) {
		if param, ok := node.(commandsurface.ParameterPart); ok && param.Name == "!" {
			reads++
		}
	})
	return reads
}

// remainderActsOnJobs reports whether any statement in the remainder or a
// restored function invokes job-control commands or references jobs.
func remainderActsOnJobs(root *frame, tail *programTail) bool {
	stmts := make([]commandsurface.Statement, 0, len(tail.commands)+len(root.state.functions))
	for _, cmd := range tail.commands {
		stmts = append(stmts, cmd.statement)
	}
	for _, fn := range root.state.functions {
		stmts = append(stmts, fn.decl.Body)
	}
	acts := false
	for _, s := range stmts {
		if countLastJobReads(s) > 0 {
			return true
		}
	}
	commandsurface.WalkSimpleCommands(stmts, func(simple commandsurface.SimpleCommand) {
		if acts || len(simple.Words) == 0 {
			return
		}
		if name, literal := commandsurface.StaticWordText(simple.Words[0]); literal {
			switch name {
			case "wait", "jobs", "kill", "eval", "source":
				acts = true
				return
			}
		}
		for _, word := range simple.Words[1:] {
			if text, literal := commandsurface.StaticWordText(word); literal && strings.HasPrefix(text, "%") {
				acts = true
				return
			}
		}
	})
	return acts
}

func waitNamesJob(words []commandsurface.DeferredWord) bool {
	return slices.ContainsFunc(words, func(word commandsurface.DeferredWord) bool {
		text, literal := commandsurface.StaticWordText(word)
		return !literal || !strings.HasPrefix(text, "-")
	})
}

func lastJobSpans(parts []commandsurface.WordNode) []toolcontract.SourceSpan {
	var spans []toolcontract.SourceSpan
	for _, part := range parts {
		switch part := part.(type) {
		case commandsurface.DoubleQuotedPart:
			spans = append(spans, lastJobSpans(part.Parts)...)
		case commandsurface.ParameterPart:
			if part.Name == "!" && part.Operator == "" && !part.Length && part.Slice == nil {
				spans = append(spans, part.Span)
			}
		}
	}
	return spans
}

// hadEffects reports whether an execution under span may have changed
// something. An execution inside a function or sourced file counts through the
// call that reached it.
func (e *evaluation) hadEffects(span toolcontract.SourceSpan) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	byID := make(map[string]ChildRecord, len(e.children))
	for _, child := range e.children {
		byID[child.Identity.ExecutionID] = child
	}
	for _, child := range e.children {
		if child.Result.EffectCertainty == toolcontract.EffectNone {
			continue
		}
		for reached, ok := child, true; ok; reached, ok = byID[reached.Identity.ParentExecutionID] {
			if reached.SourceUnitID == e.ports.Invocation.SourceUnitID && within(span, reached.Span) {
				return true
			}
		}
	}
	return false
}

type sourceEdit struct {
	span  toolcontract.SourceSpan
	parts []ResumePart
}

func applyEdits(source string, edits []sourceEdit) ([]ResumePart, bool) {
	slices.SortFunc(edits, func(a, b sourceEdit) int { return a.span.StartByte - b.span.StartByte })
	var parts []ResumePart
	at := 0
	for _, edit := range edits {
		if edit.span.StartByte < at || edit.span.EndByte < edit.span.StartByte || edit.span.EndByte > len(source) {
			return nil, false
		}
		parts = append(append(parts, ResumePart{Text: source[at:edit.span.StartByte]}), edit.parts...)
		at = edit.span.EndByte
	}
	return append(parts, ResumePart{Text: source[at:]}), true
}

func within(outer, inner toolcontract.SourceSpan) bool {
	return inner.StartByte >= outer.StartByte && inner.EndByte <= outer.EndByte
}

func plainToken(text string) bool {
	return text != "" && text[0] != '-' && strings.Trim(text, "-_.0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") == ""
}
