package commandprogram

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"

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
	// (for example, a multi-field expansion where only some fields are held, or
	// an unquotable option prefix).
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
// waited at, with the time left, and everything after it, plus the call's cwd
// when one was named. Command and Unavailable are mutually exclusive.
type Resume struct {
	Command     string    `json:"command,omitempty"`
	Cwd         string    `json:"cwd,omitempty"`
	Unavailable ResumeGap `json:"unavailable,omitempty"`
}

// ResumePlan is a resume command whose durations are kept as the moments they
// end, so that it can be stated at any later time.
type ResumePlan struct {
	Parts []ResumePart `json:"parts,omitempty"`
	Cwd   string       `json:"cwd,omitempty"`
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
	return &Resume{Command: renderParts(p.Parts, now), Cwd: p.Cwd}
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
	parts, jobs, gap := e.resumeParts(context.WithoutCancel(ctx), root, plan, held)
	if gap != "" {
		return ResumePlan{Unavailable: gap}
	}
	return ResumePlan{Parts: parts, Cwd: e.ports.Cwd, Jobs: jobs}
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
	usesJobs, gap := e.resumeJobs(root, tail, edits, held)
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
	edited, ok := applyEdits(strings.TrimRight(tail.source, " \t\r\n"), edits)
	if !ok {
		return nil, false, ResumeGapWordForm
	}
	parts = append(parts, edited...)
	command := renderParts(parts, e.clock().Now())
	switch {
	case len(command) > maximumResumeBytes:
		return nil, false, ResumeGapLength
	case HoldsSecretMark(command) || toolcontract.SecretReferenceTokenPattern.MatchString(command):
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
		out = append(out, rootCommand{
			statement: s,
			connector: connector,
			text:      strings.TrimRight(source[s.Span.StartByte:s.Span.EndByte], " \t\r\n;"),
		})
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
	if statementReadsExitStatus(at.statement) {
		return nil, nil, ResumeGapState
	}
	if loop, ok := at.statement.Command.(commandsurface.WhileLoop); ok {
		sleep, ok := e.resumeLoop(loop, tail, held)
		if !ok {
			return nil, nil, ResumeGapPosition
		}
		prelude = append(prelude, ResumePart{Text: "sleep"})
		for _, part := range sleep.parts() {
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
	if !simple || last.Negated || last.Background || len(last.Redirects) > 0 || len(command.Words) == 0 || len(command.Assignments) > 0 {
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
			option := ""
			if prefix := field.SlicedPrefix(); prefix != "" {
				quoted, err := syntax.Quote(prefix, syntax.LangBash)
				if err != nil {
					return nil, ResumeGapWordForm
				}
				option = quoted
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
			g.slots[idx] = wordSlot{option: option, text: entry.parts()[i]}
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

// resumeJobs checks the remainder and any restored functions for job
// dependencies. Only the interrupted live wait (covered by held/restated) is
// rewritten; everything after it is left untouched. Any un-restated $!, bare
// wait, jobs, eval, or source produces no resume command. A job this program
// started, which the remainder may need without naming it, or any explicit job
// reference (named wait/kill/pkill/fg/bg/disown) marks the plan as
// job-dependent.
func (e *evaluation) resumeJobs(root *frame, tail *programTail, restated []sourceEdit, held []*heldWords) (bool, ResumeGap) {
	e.mu.Lock()
	hasJobs := len(e.jobs) > 0
	e.mu.Unlock()
	hasJobs = hasJobs || slices.ContainsFunc(held, func(entry *heldWords) bool { return entry.jobs })
	tailStmts := make([]commandsurface.Statement, len(tail.commands))
	for i, cmd := range tail.commands {
		tailStmts[i] = cmd.statement
	}
	tailUsesJobs, gap := inspectStatementsForJobs(tailStmts, restated)
	if gap != "" {
		return false, gap
	}
	if len(root.state.functions) > 0 {
		fnStmts := make([]commandsurface.Statement, 0, len(root.state.functions))
		for _, fn := range root.state.functions {
			fnStmts = append(fnStmts, fn.decl.Body)
		}
		fnUsesJobs, fnGap := inspectStatementsForJobs(fnStmts, nil)
		if fnGap != "" {
			return false, fnGap
		}
		return hasJobs || tailUsesJobs || fnUsesJobs, ""
	}
	return hasJobs || tailUsesJobs, ""
}

func inspectStatementsForJobs(stmts []commandsurface.Statement, restated []sourceEdit) (bool, ResumeGap) {
	var gap ResumeGap
	commandsurface.WalkWordNodes(stmts, func(node commandsurface.WordNode) {
		if gap != "" {
			return
		}
		if param, ok := node.(commandsurface.ParameterPart); ok && param.Name == "!" {
			if !withinAnyEdit(restated, param.Span) {
				gap = ResumeGapState
			}
		}
	})
	if gap != "" {
		return false, gap
	}
	usesJobs := false
	commandsurface.WalkSimpleCommands(stmts, func(simple commandsurface.SimpleCommand) {
		if gap != "" {
			return
		}
		words, ok := unwrapCommandPrefix(simple.Words, restated)
		if !ok {
			gap = ResumeGapState
			return
		}
		if len(words) == 0 {
			return
		}
		name, literal := commandsurface.StaticWordText(words[0])
		if !literal {
			gap = ResumeGapState
			return
		}
		switch name {
		case "jobs", "eval", "source", ".":
			gap = ResumeGapState
		case "wait":
			if withinAnyEdit(restated, words[0].Span) || waitsOnQuery(words[1:]) {
				return
			}
			if !waitNamesJob(words[1:]) {
				gap = ResumeGapState
				return
			}
			usesJobs = true
		case "kill", "pkill", "fg", "bg", "disown":
			usesJobs = true
		}
	})
	if gap != "" {
		return false, gap
	}
	return usesJobs, ""
}

func statementReadsExitStatus(stmt commandsurface.Statement) bool {
	reads := false
	commandsurface.WalkWordNodes([]commandsurface.Statement{stmt}, func(node commandsurface.WordNode) {
		if reads {
			return
		}
		if param, ok := node.(commandsurface.ParameterPart); ok && (param.Name == "?" || param.Name == "PIPESTATUS") {
			reads = true
		}
	})
	return reads
}

func withinAnyEdit(edits []sourceEdit, span toolcontract.SourceSpan) bool {
	return slices.ContainsFunc(edits, func(edit sourceEdit) bool { return spanWithin(edit.span, span) })
}

// unwrapCommandPrefix strips leading prefix wrappers (command, builtin, timeout)
// so nested job-control commands like "timeout 600 wait" are inspected directly.
// It returns ok=false when an unrecognized option or non-literal word before
// the wrapped command prevents determining which command will run.
func unwrapCommandPrefix(words []commandsurface.DeferredWord, restated []sourceEdit) ([]commandsurface.DeferredWord, bool) {
	for len(words) > 0 {
		name, literal := commandsurface.StaticWordText(words[0])
		if !literal {
			return words, true
		}
		switch name {
		case "command", "builtin":
			i := 1
			for i < len(words) {
				text, lit := commandsurface.StaticWordText(words[i])
				if !lit {
					return nil, false
				}
				if !strings.HasPrefix(text, "-") || text == "-" {
					break
				}
				i++
				if text == "--" {
					break
				}
				if name == "builtin" {
					return nil, false
				}
				for _, r := range text[1:] {
					if r != 'p' && r != 'v' && r != 'V' {
						return nil, false
					}
				}
			}
			words = words[i:]
		case "timeout":
			next, ok := unwrapTimeoutPrefix(words[1:], restated)
			if !ok {
				return nil, false
			}
			words = next
		default:
			return words, true
		}
	}
	return words, true
}

func unwrapTimeoutPrefix(words []commandsurface.DeferredWord, restated []sourceEdit) ([]commandsurface.DeferredWord, bool) {
	i := 0
	for i < len(words) {
		text, lit := commandsurface.StaticWordText(words[i])
		if !lit {
			if withinAnyEdit(restated, words[i].Span) {
				// Restated duration operand; the wrapped command follows it.
				i++
				return words[i:], true
			}
			return nil, false
		}
		if !strings.HasPrefix(text, "-") || text == "-" {
			break
		}
		i++
		if text == "--" {
			break
		}
		switch {
		case text == "--preserve-status" || text == "--foreground" || text == "--verbose":
			continue
		case strings.HasPrefix(text, "--kill-after=") || strings.HasPrefix(text, "--signal="):
			continue
		case text == "--kill-after" || text == "--signal":
			if i >= len(words) {
				return nil, false
			}
			if _, vlit := commandsurface.StaticWordText(words[i]); !vlit {
				return nil, false
			}
			i++
		case strings.HasPrefix(text, "--"):
			return nil, false
		default:
			// Short option cluster (e.g. -v, -k 5, -k5, -vk 5, -s TERM).
			for pos, r := range text[1:] {
				switch r {
				case 'v':
					continue
				case 'k', 's':
					if pos+1 < len(text[1:]) {
						// Attached value in the same word.
						break
					}
					if i >= len(words) {
						return nil, false
					}
					if _, vlit := commandsurface.StaticWordText(words[i]); !vlit {
						return nil, false
					}
					i++
				default:
					return nil, false
				}
				break
			}
		}
	}
	if i >= len(words) {
		return nil, false
	}
	if _, lit := commandsurface.StaticWordText(words[i]); !lit && !withinAnyEdit(restated, words[i].Span) {
		return nil, false
	}
	return words[i+1:], true
}

// waitsOnQuery reports a wait that is given its query, which needs no job.
func waitsOnQuery(words []commandsurface.DeferredWord) bool {
	return slices.ContainsFunc(words, func(word commandsurface.DeferredWord) bool {
		text, literal := commandsurface.StaticWordText(word)
		first, _, _ := strings.Cut(strings.ToUpper(strings.TrimSpace(text)), " ")
		return literal && (first == "SELECT" || first == "WITH")
	})
}

func waitNamesJob(words []commandsurface.DeferredWord) bool {
	return slices.ContainsFunc(words, func(word commandsurface.DeferredWord) bool {
		text, literal := commandsurface.StaticWordText(word)
		return !literal || !strings.HasPrefix(text, "-")
	})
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
			if reached.SourceUnitID == e.ports.Invocation.SourceUnitID && spanWithin(span, reached.Span) {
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

func spanWithin(outer, inner toolcontract.SourceSpan) bool {
	return inner.StartByte >= outer.StartByte && inner.EndByte <= outer.EndByte
}
