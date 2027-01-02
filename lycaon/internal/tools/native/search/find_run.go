package search

import (
	"errors"
	"io"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// findRun is one bound find invocation.
type findRun struct {
	inv        *invocation
	walker     *walker
	expr       *findNode
	actions    bool
	depthFirst bool
	maxDepth   int
	minDepth   int
	now        time.Time
	// followAll is -L, followArgs -H; sameDevice is -x/-xdev/-mount.
	followAll, followArgs, sameDevice bool
	device                            uint64
	ancestors                         map[[2]uint64]string
	// parser lets a primary read a following operand (BSD -depth N).
	parser       *findParser
	pruned       bool
	multiOperand bool
	batches      []*execBatch
	children     int64
	deletes      *foundDeletes
}

// foundDeletes is what -delete would take. entries holds every path; changes
// those that it may take one by one.
type foundDeletes struct {
	entries []string
	changes []native.RuledChange
}

// execBatch accumulates one -exec ... {} + primary's paths.
type execBatch struct {
	words     commandprogram.Fields
	span      toolcontract.SourceSpan
	paths     commandprogram.Fields
	bytes     int64
	baseBytes int64
	budget    commandprogram.BatchBudget
}

func unavailable(form, reason string) error {
	return &toolrejection.ToolReject{Code: policycode.CommandNativeFormUnsupported, Data: map[string]any{"command": form, "detail": reason}}
}

// runFind preserves byte order and the requested depth and link traversal.
func runFind(inv *invocation) error {
	if err := reviewDeletes(inv); err != nil {
		return err
	}
	return inv.find(nil)
}

// reviewDeletes settles the path rules for what -delete takes before it takes
// the first, and finds the repositories that go as a whole. Each of those is one
// removal; an entry of any other repository's .git stays refused. With -exec in the expression what is found depends on the programs
// it runs, and a folder that -empty finds only once its files are gone is not
// known either; such entries are settled in their own step.
func reviewDeletes(inv *invocation) error {
	if !inv.flag("-delete") || inv.flag("-exec") {
		return nil
	}
	quiet := *inv
	quiet.stderr, quiet.out = io.Discard, newOutput(inv.ctx, io.Discard, inv.owners.streamBytes())
	found := foundDeletes{}
	err := quiet.find(&found)
	inv.releases, inv.pins, inv.pinReleases = quiet.releases, quiet.pins, quiet.pinReleases
	if err != nil {
		return inv.ctx.Err() // The run itself meets the same failure and reports it.
	}
	if inv.repositories, err = native.WholeRepositories(inv.ctx, found.entries); err != nil {
		return err
	}
	if err = native.CheckRepositoriesUnused(inv.ctx, inv.tc, inv.repositories); err != nil {
		return err
	}
	if inv.ctx, err = native.ReviewBatch(inv.ctx, inv.tc, inv.repositories, func(tc tools.ToolContext, folder string) error {
		return inv.owners.Remover.RemoveTree(inv.ctx, tc, folder)
	}); err != nil {
		return err
	}
	if len(inv.tc.Files.PathRules) == 0 {
		return nil
	}
	found.changes = slices.DeleteFunc(found.changes, func(change native.RuledChange) bool {
		return inv.repositoryOver(change.From.Abs) != ""
	})
	inv.tc, err = native.ReviewRuledChanges(inv.ctx, inv.tc, inv.owners.Revisions.Memory, found.changes)
	return err
}

// repositoryOver is the repository folder removed as a whole that holds path.
func (inv *invocation) repositoryOver(path string) string {
	for _, folder := range inv.repositories {
		if confine.PathAtOrUnder(path, folder) {
			return folder
		}
	}
	return ""
}

// find runs the expression. With deletes set, -delete adds to it and removes
// nothing.
func (inv *invocation) find(deletes *foundDeletes) error {
	inv.failure = 1
	r := &findRun{inv: inv, walker: newWalker(inv), maxDepth: -1, now: time.Now(), deletes: deletes}
	defer r.walker.close()
	r.walker.lazy = true
	if inv.owners.Now != nil {
		r.now = inv.owners.Now()
	}
	operands := splitFind(inv.argv)
	for _, apply := range operands.leading {
		apply(r)
	}
	starts := operands.starts.Values()
	if len(starts) == 0 {
		starts = []string{"."}
	}
	if len(operands.expression) > 0 {
		p := &findParser{run: r, items: operands.expression}
		r.parser = p
		expr, err := p.parseOr()
		if errors.Is(err, errFindAbort) {
			return nil
		}
		if err != nil {
			return err
		}
		if p.pos < len(p.items) {
			word, _ := p.word()
			return inv.usage(word, "an operator or primary; unbalanced )")
		}
		r.expr = expr
	}
	if !r.actions {
		emitPath := &findNode{op: "primary", key: "-print", test: func(r *findRun, e entry) (bool, error) { return true, r.inv.out.text(e.display, "\n") }}
		if r.expr == nil {
			r.expr = emitPath
		} else {
			r.expr = &findNode{op: "and", left: r.expr, right: emitPath}
		}
	}
	findPlan, canIndex := classifyFindPlan(r)
	r.multiOperand = len(starts) > 1
	for _, start := range starts {
		e, err := r.walker.operand(start, r.followAll || r.followArgs)
		if err != nil {
			if reason, ok := projectpaths.UtilityFailure(inv.tc.Effects.Out, start, err); ok {
				inv.fail(false, "'%s': %s", start, reason)
				continue
			}
			return err
		}
		r.device, r.ancestors = e.stat.Device, map[[2]uint64]string{}
		if canIndex && e.dir() && !e.link && !e.followed {
			handled, err := r.visitIndexed(e, findPlan)
			if err != nil {
				return err
			}
			if handled {
				continue
			}
		}
		if err := r.visit(e); err != nil {
			return err
		}
	}
	for _, batch := range r.batches {
		if err := r.flush(batch); err != nil {
			return err
		}
	}
	return nil
}

// findLeadingOptions are the global options written before the starting points.
var findLeadingOptions = map[string]func(*findRun){
	"-E": func(*findRun) {},
	"-s": func(*findRun) {},
	"-P": func(r *findRun) { r.followAll, r.followArgs = false, false },
	"-x": func(r *findRun) { r.sameDevice = true },
	"-H": func(r *findRun) { r.followArgs, r.followAll = true, false },
	"-L": func(r *findRun) { r.followAll, r.followArgs = true, false },
	"-d": func(r *findRun) { r.depthFirst = true },
}

// findOperands is find's argv in its written order: leading options, starting
// points, then the expression.
type findOperands struct {
	leading    []func(*findRun)
	starts     commandprogram.Fields
	expression []commandprogram.BoundItem
}

func splitFind(argv commandprogram.BoundArgv) findOperands {
	out := findOperands{expression: argv.Items}
	for len(out.expression) > 0 && out.expression[0].Option != nil {
		apply, ok := findLeadingOptions[out.expression[0].Option.Key]
		if !ok {
			return out
		}
		out.leading, out.expression = append(out.leading, apply), out.expression[1:]
	}
	for len(out.expression) > 0 && out.expression[0].Operand != nil && !expressionWord(out.expression[0].Operand.Value) {
		out.starts, out.expression = append(out.starts, *out.expression[0].Operand), out.expression[1:]
	}
	return out
}

// expressionWord reports an operator word that ends the starting points.
func expressionWord(word string) bool { return word == "!" || word == "(" || word == ")" }

func (r *findRun) visit(e entry) error {
	if err := r.inv.ctx.Err(); err != nil {
		return err
	}
	if !r.actions {
		if _, err := r.inv.out.w.Write(nil); err != nil {
			return err
		}
	}
	if e.dir() || e.link {
		var err error
		e, err = r.walker.inspect(e)
		if err != nil {
			if _, ok := projectpaths.UtilityFailure(r.inv.tc.Effects.Out, e.display, err); ok {
				return nil
			}
			return err
		}
	}
	inRange := e.depth >= r.minDepth && (r.maxDepth < 0 || e.depth <= r.maxDepth)
	descend := e.dir() && !e.link && (r.maxDepth < 0 || e.depth < r.maxDepth) && (!r.sameDevice || e.stat.Device == r.device)
	if descend && (r.followAll || r.followArgs) {
		if id, ok := identity(e.stat); ok {
			if first, loop := r.ancestors[id]; loop {
				r.inv.fail(false, "File system loop detected; '%s' is part of the same file system loop as '%s'.", e.display, first)
				descend = false
			} else {
				r.ancestors[id] = e.display
				defer delete(r.ancestors, id)
			}
		}
	}
	if !r.depthFirst {
		r.pruned = false
		if inRange {
			if _, err := r.expr.eval(r, e); err != nil {
				return err
			}
		}
		if r.pruned {
			return nil
		}
	}
	if descend {
		children, release, err := r.walker.children(e, r.followAll)
		defer release()
		if err != nil {
			reason, ok := projectpaths.UtilityFailure(r.inv.tc.Effects.Out, e.display, err)
			if !ok {
				return err
			}
			r.inv.fail(false, "'%s': %s", e.display, reason)
		}
		for _, child := range children {
			if err := r.visit(child); err != nil {
				return err
			}
		}
	}
	if r.depthFirst && inRange {
		_, err := r.expr.eval(r, e)
		return err
	}
	return nil
}

// execPrimary binds -exec CMD ARGS ; (once per entry, true on status zero)
// or -exec CMD ARGS {} + (serial batches within argv_bytes; always true).
// Each child is an ordinary program child: the evaluator's dispatcher
// resolves, admits and records it as it does any reached command.
func (r *findRun) execPrimary(option commandprogram.BoundOption) (*findNode, error) {
	inv := r.inv
	if inv.dispatch == nil {
		return nil, unavailable("find -exec", "no program dispatcher is attached to this invocation")
	}
	words := option.Values
	if option.Terminator == "+" {
		head := words[:len(words)-1]
		for _, word := range head {
			if strings.Contains(word.Value, "{}") {
				return nil, inv.usage(word.Value, "one {} immediately before + in -exec ... {} +")
			}
		}
		budget := commandprogram.NewBatchBudget(r.inv.owners.Revisions.Memory, r.inv.request.Invocation.Scope.Directory, r.inv.owners.limit("argv_bytes"), r.inv.owners.limit("expanded_fields"), 1)
		batch := &execBatch{words: head, span: words[len(words)-1].Span, budget: budget}
		r.batches = append(r.batches, batch)
		return &findNode{op: "primary", test: func(r *findRun, e entry) (bool, error) {
			if e.leavesOut() {
				return true, nil
			}
			return true, r.batch(batch, e.display)
		}}, nil
	}
	return &findNode{op: "primary", test: func(r *findRun, e entry) (bool, error) {
		if e.leavesOut() {
			return false, nil
		}
		argv := make(commandprogram.Fields, len(words))
		for i, word := range words {
			argv[i] = commandprogram.Field{Value: strings.ReplaceAll(word.Value, "{}", e.display), Span: word.Span}
		}
		result, err := r.dispatch(argv)
		if err != nil {
			return false, err
		}
		return result.Status == 0, nil
	}}, nil
}

func (r *findRun) batch(b *execBatch, path string) error {
	maximum := r.inv.owners.limit("argv_bytes")
	if b.bytes == 0 {
		for _, word := range b.words {
			b.bytes += int64(len(word.Value)) + 1
			b.baseBytes = b.bytes
		}
	}
	size := int64(len(path)) + 1
	fields := int64(len(b.words) + len(b.paths) + 1)
	if (b.bytes+size > maximum || !b.budget.Fits(b.bytes+size, fields)) && len(b.paths) > 0 {
		if err := r.flush(b); err != nil {
			return err
		}
	}
	if !b.budget.Fits(b.bytes+size, int64(len(b.words)+len(b.paths)+1)) {
		return b.budget.Refusal(b.bytes+size, int64(len(b.words)+len(b.paths)+1))
	}
	b.paths = append(b.paths, commandprogram.Field{Value: path, Span: b.span})
	b.bytes += size
	return nil
}

func (r *findRun) flush(b *execBatch) error {
	if len(b.paths) == 0 {
		return nil
	}
	argv := append(append(commandprogram.Fields{}, b.words...), b.paths...)
	b.paths, b.bytes = nil, b.baseBytes
	result, err := r.dispatch(argv)
	if err != nil {
		return err
	}
	if result.Status != 0 {
		r.inv.status = max(r.inv.status, 1)
	}
	return nil
}

// dispatch hands one -exec child to the evaluator frame as an ordinary
// program child of this find execution. An ordinary child failure is a
// false test; a refusal, interruption or owner stop ends find with it.
func (r *findRun) dispatch(argv commandprogram.Fields) (toolcontract.ProducerResult, error) {
	inv := r.inv
	r.children++
	if maximum := inv.owners.limit("child_executions"); maximum > 0 && r.children > maximum {
		return toolcontract.ProducerResult{}, tools.CommandLimitExceeded("child_executions", maximum, r.children)
	}
	spec, native, err := commandprogram.ResolveCommand(argv)
	if err != nil {
		return toolcontract.ProducerResult{}, err
	}
	operation := toolcontract.ExternalLaunchForm()
	if native {
		operation = spec.Name
	}
	statement := inv.request.Statement
	request := commandprogram.OperationRequest{
		Invocation:  commandprogram.NextExecution(inv.request.Invocation, string(statement.ID), statement.Span),
		OperationID: operation, Statement: statement, Argv: argv, Environment: inv.request.Environment, Pipeline: inv.request.Pipeline, Check: inv.request.Check,
		Marks: inv.request.Marks, StatedSecrets: inv.request.StatedSecrets,
	}
	if native && len(spec.Effects) == 1 {
		request.EffectMode = spec.Effects[0].Mode
	}
	if err := inv.out.drain(); err != nil {
		return toolcontract.ProducerResult{}, err
	}
	streams := commandprogram.Streams{Input: commandprogram.NullInput(), Output: inv.out, Error: inv.stderr}
	var call commandprogram.CallOutcome
	if native && !spec.ProgramSelector {
		call, err = inv.dispatch.Invoke(inv.ctx, request, streams)
	} else {
		call, err = inv.dispatch.Launch(inv.ctx, request, streams)
	}
	result := call.Checked(err).Control()
	if invalid := result.Validate(); invalid != nil {
		return result, errors.Join(err, invalid)
	}
	switch result.Terminal {
	case toolcontract.ProducerCompleted, toolcontract.ProducerFailed:
		if result.StopCode.IsZero() {
			return result, nil
		}
		fallthrough
	case toolcontract.ProducerRefused, toolcontract.ProducerInterrupted:
		if err == nil {
			err = &toolrejection.ToolReject{Code: result.StopCode, Data: map[string]any{"command": spec.Name}}
		}
		return result, err
	}
	return result, nil
}

// remove routes one entry through the recoverable removal owner. The
// starting point "." is never removed. A non-empty directory or missing
// entry is an ordinary failure; other refusals stop find.
func (r *findRun) remove(e entry) (bool, error) {
	inv := r.inv
	if e.display == "." || e.display == "./" {
		return true, nil
	}
	path := e.bound.Resolved.Abs
	folder := inv.repositoryOver(path)
	if folder != "" && folder != path {
		// It goes with the folder, which find reaches last.
		return true, nil
	}
	target, err := inv.paths.Bind(inv.ctx, e.display, true)
	if r.deletes != nil {
		r.deletes.entries = append(r.deletes.entries, path)
		if err == nil {
			r.deletes.changes = append(r.deletes.changes, native.RuledChange{Op: api.SourceChangeOpDelete, From: target.Resolved})
		}
		return true, nil
	}
	switch {
	case err != nil:
	case folder != "":
		err = inv.owners.Remover.RemoveTree(inv.ctx, inv.tc, folder)
	default:
		if err = inv.owners.Revisions.SaveDrafts(inv.ctx, inv.tc, target.Resolved.Abs, true); err == nil {
			err = inv.owners.Remover.RemoveRecoverable(inv.ctx, inv.tc, target)
		}
	}
	if err == nil {
		inv.effects = toolcontract.EffectCompleted
		return true, nil
	}
	reason, ok := projectpaths.UtilityFailure(inv.tc.Effects.Out, e.display, err)
	if reject := toolrejection.AsToolReject(err); reject != nil {
		switch reject.Code {
		case policycode.DeleteNotEmpty:
			reason, ok = projectpaths.UtilityMessage(syscall.ENOTEMPTY), true
		case policycode.DeleteNotFound:
			reason, ok = projectpaths.UtilityMessage(syscall.ENOENT), true
		}
	}
	if !ok {
		return false, err
	}
	inv.fail(false, "cannot delete '%s': %s", e.display, reason)
	return false, nil
}
