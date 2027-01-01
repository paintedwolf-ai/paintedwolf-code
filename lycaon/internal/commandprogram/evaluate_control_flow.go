package commandprogram

import (
	"context"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/commandsurface"
)

// controlFlow evaluates compound branching and loop statements on behalf of a frame.
type controlFlow struct {
	frame *frame
}

// condition evaluates a test list; its ordinary status selects the branch.
func (cf controlFlow) condition(ctx context.Context, list []commandsurface.Statement) (bool, signal, error) {
	f := cf.frame
	test := *f
	test.errexitIgnored, test.failureHandled = true, true
	sig, err := test.statements(ctx, list)
	if err != nil || sig.kind != signalNext || f.state.control.Exited() {
		return false, sig, err
	}
	return f.state.control.Status() == 0, signal{}, nil
}

func (cf controlFlow) conditional(ctx context.Context, s commandsurface.Statement, c commandsurface.Conditional) (signal, error) {
	f := cf.frame
	for branch := &c; branch != nil; branch = branch.Else {
		taken := true
		if len(branch.Condition) > 0 {
			ok, sig, err := cf.condition(ctx, branch.Condition)
			if err != nil || sig.kind != signalNext || f.state.control.Exited() {
				return sig, err
			}
			taken = ok
		}
		if taken {
			*f.rest = branch.Then
			return f.statements(ctx, branch.Then)
		}
		*f.rest = (*f.rest)[len(branch.Condition)+len(branch.Then):]
	}
	return signal{}, f.state.compoundStatus(s.SyntaxLocation, "if", 0)
}

// loopBody runs one iteration and resolves break/continue addressed to it.
// done reports that the loop must stop iterating.
func (cf controlFlow) loopBody(ctx context.Context, body []commandsurface.Statement) (sig signal, done bool, err error) {
	f := cf.frame
	f.loops++
	defer func() { f.loops-- }()
	sig, err = f.statements(ctx, body)
	if err != nil || f.state.control.Exited() {
		return signal{}, true, err
	}
	switch sig.kind {
	case signalBreak:
		if sig.levels > 1 {
			return signal{kind: signalBreak, levels: sig.levels - 1}, true, nil
		}
		return signal{}, true, nil
	case signalContinue:
		if sig.levels > 1 {
			return signal{kind: signalContinue, levels: sig.levels - 1}, true, nil
		}
	case signalReturn:
		return sig, true, nil
	case signalNext:
	}
	return signal{}, false, nil
}

// round is the flow of one more evaluation of the loop's condition.
func (cf controlFlow) round(loop *commandsurface.WhileLoop) controlFlow {
	f := *cf.frame
	f.round = &checkRound{loop: loop, parent: cf.frame.round}
	return controlFlow{frame: &f}
}

// Loop status is the last body status, or 0 when the body never ran. Each test
// evaluation and each item is one loop_iterations unit charged before it runs.
// while runs the body after a zero condition status, until after a nonzero one.
func (cf controlFlow) whileLoop(ctx context.Context, s commandsurface.Statement, c commandsurface.WhileLoop) (signal, error) {
	f := cf.frame
	status := 0
	for {
		if ctx.Err() != nil {
			return signal{}, f.interrupt(ctx)
		}
		if err := f.e.charge(f, s.SyntaxLocation, "loop_iterations", 1); err != nil {
			return signal{}, err
		}
		ok, sig, err := cf.round(&c).condition(ctx, c.Condition)
		if err != nil || sig.kind != signalNext || f.state.control.Exited() {
			return sig, err
		}
		if ok == c.Until {
			break
		}
		sig, done, err := cf.loopBody(ctx, c.Body)
		status = f.state.control.Status()
		if err != nil || sig.kind != signalNext {
			return sig, err
		}
		if done {
			break
		}
	}
	return signal{}, cf.loopStatus(s, status)
}

func (cf controlFlow) forLoop(ctx context.Context, s commandsurface.Statement, c commandsurface.ForLoop) (signal, error) {
	f := cf.frame
	items := f.positional
	if !c.Positional {
		var fields Fields
		prevented, err := f.expanding(ctx, s.SyntaxLocation, func(g *frame) error {
			var err error
			fields, err = g.expandWords(ctx, c.Items)
			return err
		})
		if prevented || err != nil {
			return signal{}, err
		}
		items = fields.Values()
	}
	status := 0
	for _, item := range items {
		if ctx.Err() != nil {
			return signal{}, f.interrupt(ctx)
		}
		if err := f.e.charge(f, s.SyntaxLocation, "loop_iterations", 1); err != nil {
			return signal{}, err
		}
		if err := f.state.vars.Assign(ctx, c.Variable, item); err != nil {
			return signal{}, f.expansionRefusal(ctx, s.SyntaxLocation, err)
		}
		sig, done, err := cf.loopBody(ctx, c.Body)
		status = f.state.control.Status()
		if err != nil || sig.kind != signalNext {
			return sig, err
		}
		if done {
			break
		}
	}
	return signal{}, cf.loopStatus(s, status)
}

func (cf controlFlow) loopStatus(s commandsurface.Statement, status int) error {
	f := cf.frame
	if f.state.control.Exited() {
		return nil
	}
	return f.state.compoundStatus(s.SyntaxLocation, "loop", status)
}

// caseStatement matches the expanded word against each item's glob patterns
// in order and runs the first matching body; no match is status 0.
func (cf controlFlow) caseStatement(ctx context.Context, s commandsurface.Statement, c commandsurface.CaseStatement) (signal, error) {
	f := cf.frame
	var subject string
	prevented, err := f.expanding(ctx, s.SyntaxLocation, func(g *frame) error {
		var err error
		subject, err = g.state.expander.ExpandScalar(ctx, g.scope(), c.Word)
		return err
	})
	if prevented || err != nil {
		return signal{}, err
	}
	if HoldsSecretMark(subject) {
		for _, item := range c.Items {
			if slices.ContainsFunc(item.Patterns, statesPattern) {
				return signal{}, f.expansionRefusal(ctx, s.SyntaxLocation, opaqueSecretError(s.Span, "", "pattern"))
			}
		}
	}
	predicates := f.predicates()
	for _, item := range c.Items {
		for _, word := range item.Patterns {
			var value PredicateValue
			prevented, err := f.expanding(ctx, item.SyntaxLocation, func(g *frame) error {
				var err error
				value, err = g.state.expander.ExpandPattern(ctx, g.scope(), word)
				return err
			})
			if prevented || err != nil {
				return signal{}, err
			}
			matched, err := predicates.equalText(ctx, subject, value, true)
			if refusal := (*ExpansionError)(nil); errors.As(err, &refusal) {
				return signal{}, f.expansionRefusal(ctx, item.SyntaxLocation, err)
			}
			if err != nil && HoldsSecretMark(subject) {
				// A declined comparison ends the statement, as it ends a [ command.
				child, begun := f.begin(item.SyntaxLocation, "case")
				if begun != nil {
					return signal{}, begun
				}
				return signal{}, f.settle(ctx, child, CallOutcome{Producer: ownerResult(err)}, err)
			}
			if err != nil {
				return signal{}, f.stateRefusal(ctx, item.SyntaxLocation, err)
			}
			if matched {
				*f.rest = item.Body
				if len(item.Body) == 0 {
					return signal{}, f.state.compoundStatus(s.SyntaxLocation, "case", 0)
				}
				return f.statements(ctx, item.Body)
			}
		}
		*f.rest = (*f.rest)[len(item.Body):]
	}
	return signal{}, f.state.compoundStatus(s.SyntaxLocation, "case", 0)
}
