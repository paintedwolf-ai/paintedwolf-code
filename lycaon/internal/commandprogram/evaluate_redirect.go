package commandprogram

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// stagedRedirect is one opened output destination and its own execution.
type stagedRedirect struct {
	frame       *frame
	run         *childRun
	operator    string
	target      string
	errorStream io.Writer
	output      StagedOutput
}

func (o *stagedRedirect) finish(ctx context.Context, publish bool) error {
	if !publish {
		err := o.output.Abandon(ctx)
		if o.target != "" && !isNullRedirectTarget(o.target) {
			if _, isProcSubst := o.output.(*procSubstStagedOutput); !isProcSubst {
				errStream := o.frame.e.ports.Streams.Error
				if errStream == nil {
					errStream = o.errorStream
				}
				if errStream != nil {
					_, stopped := o.frame.state.latch.Stop()
					reason := o.frame.publish.ineligibilityReason()
					if !stopped || reason != "" {
						if reason == "" {
							reason = "the command did not finish"
						}
						_, _ = fmt.Fprintf(errStream, "%s was not written because %s\n", visibleDiagnosticText(o.target), reason)
					}
				}
			}
		}
		o.run.settle(ctx, toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err)
		return err
	}
	published, err := o.output.Publish(ctx)
	if err != nil {
		result := ownerResult(err)
		if report := o.frame.e.ports.Refusals; report != nil {
			report(ctx, o.errorStream, RefusalReport{Operation: o.operator, Operand: o.target, Code: result.StopCode, Span: o.run.inv.Span, Cause: err})
		}
		return o.frame.settle(ctx, o.run, CallOutcome{Producer: result}, err)
	}
	certainty := toolcontract.EffectCompleted
	if published.PublishedRevision == "" {
		certainty = toolcontract.EffectNone
	}
	o.run.settle(ctx, toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: certainty, Evidence: toolcontract.OperationEvidence{OwnerRef: published.PublishedRevision}}, nil)
	return o.frame.state.latch.withRecordingError(nil)
}

// bind applies one redirect to g.io.streams. failed reports an ordinary failure
// (for example a failed target substitution or a refused open) after which the
// command is not run; err reports a host stop.
func (s *descriptorScope) bind(ctx context.Context, g *frame, r commandsurface.ProgramRedirect, field Field) (*stagedRedirect, bool, error) {
	if err := g.e.charge(g, r.SyntaxLocation, "statement_visits", 1); err != nil {
		return nil, false, err
	}
	switch r.Operator {
	case ">&":
		src := copiedDescriptor(r)
		if !g.io.streams.hasWriter(src) {
			return nil, true, g.builtinStatus(r.SyntaxLocation, r.Operator, 1)
		}
		g.io.streams.SetWriter(redirectDescriptor(r), g.io.streams.Writer(src))
		return nil, false, nil
	case "<&":
		src := copiedDescriptor(r)
		if !g.io.streams.hasReader(src) {
			return nil, true, g.builtinStatus(r.SyntaxLocation, r.Operator, 1)
		}
		g.io.streams.SetReader(redirectDescriptor(r), g.io.streams.Reader(src))
		return nil, false, nil
	}
	var child *childRun
	var err error
	if r.Operator == "<" && field.ProcessSubstitution() == nil && field.Value != "/dev/null" && !strings.EqualFold(field.Value, "NUL") {
		child, err = g.beginRecorded(ctx, r.SyntaxLocation, r.Operator)
	} else {
		child, err = g.begin(r.SyntaxLocation, r.Operator)
	}
	if err != nil {
		return nil, false, err
	}
	child.producer = false
	if r.Operator == "<" {
		if subst := field.ProcessSubstitution(); subst != nil {
			if input, ok := subst.OpenReader(); ok {
				in := newSharedInput(input, input.Close)
				s.inputs = append(s.inputs, in)
				g.io.streams.SetReader(redirectDescriptor(r), in)
				child.settle(ctx, ordinaryResult(0), nil)
				return nil, false, g.state.latch.withRecordingError(nil)
			}
		}
		input, err := s.input.OpenInput(ctx, InputDestination{Invocation: child.inv, Statement: s.statementID, Redirect: r, Target: field, Reader: s.reader, ReaderStreams: s.readerStreams})
		if err != nil {
			if stop := g.redirectFailure(ctx, child, r.Operator, field.Value, err); stop != nil {
				return nil, true, &descriptorStopFailure{Cause: stop, ExecutionID: child.inv.Identity.ExecutionID}
			}
			return nil, true, &descriptorOpenFailure{Status: g.state.control.Status(), Cause: err, ExecutionID: child.inv.Identity.ExecutionID}
		}
		in := newSharedInput(input, input.Close)
		s.inputs = append(s.inputs, in)
		g.io.streams.SetReader(redirectDescriptor(r), in)
		child.settle(ctx, ordinaryResult(0), nil)
		return nil, false, g.state.latch.withRecordingError(nil)
	}
	var staged StagedOutput
	if subst := field.ProcessSubstitution(); subst != nil {
		if writer, ok := subst.OpenWriter(); ok {
			staged = NewProcessSubstitutionStagedOutput(writer)
		}
	}
	if staged == nil {
		var openErr error
		staged, openErr = s.output.Open(ctx, OutputDestination{Invocation: child.inv, Redirect: r, Target: field, Check: g.judged, FailureHandled: g.failureHandled || g.errexitIgnored, Marks: g.e.ports.SecretMarks})
		if openErr != nil {
			if stop := g.redirectFailure(ctx, child, r.Operator, field.Value, openErr); stop != nil {
				return nil, true, &descriptorStopFailure{Cause: stop, ExecutionID: child.inv.Identity.ExecutionID}
			}
			return nil, true, &descriptorOpenFailure{Status: g.state.control.Status(), Cause: openErr, ExecutionID: child.inv.Identity.ExecutionID}
		}
	}
	errorStream := g.io.streams.Error
	switch r.Operator {
	case "&>", "&>>":
		g.io.streams.SetWriter(1, staged)
		g.io.streams.SetWriter(2, staged)
	default:
		g.io.streams.SetWriter(redirectDescriptor(r), staged)
	}
	return &stagedRedirect{frame: g, run: child, operator: r.Operator, target: field.Value, errorStream: errorStream, output: staged}, false, nil
}

func redirectDescriptor(r commandsurface.ProgramRedirect) int {
	if r.Descriptor >= 0 {
		return r.Descriptor
	}
	switch r.Operator {
	case "<", "<&", "<<", "<<-", "<<<":
		return 0
	default:
		return 1
	}
}

// redirectFailure records a refused open: owner stops latch, other failures
// leave an ordinary status 1 and the command unrun.
func (g *frame) redirectFailure(ctx context.Context, child *childRun, operator, target string, err error) error {
	result := ownerResult(err)
	if report := g.e.ports.Refusals; report != nil {
		report(ctx, g.io.streams.Error, RefusalReport{Operation: operator, Operand: target, Code: result.StopCode, Span: child.inv.Span, Cause: err})
	}
	if settleErr := g.settle(ctx, child, CallOutcome{Producer: result}, err); settleErr != nil {
		return settleErr
	}
	return nil
}

// preflight refuses, before the first statement, every reachable construct
// this evaluation cannot run: reserved function names and constructs whose
// owner port is absent. Nothing has been dispatched when it refuses.
func preflight(list []commandsurface.Statement, ports EvaluationPorts, files FrameFiles) error {
	var err error
	refuse := func(loc commandsurface.SyntaxLocation, expected string) {
		if err == nil {
			err = &EvaluationRefusal{SourceUnitID: ports.Invocation.SourceUnitID, Code: policycode.CommandSyntaxUnsupported, Node: loc, Expected: expected}
		}
	}
	commandsurface.WalkPlan(list, commandsurface.PlanVisitor{
		Statement: func(s commandsurface.Statement) {
			if s.Background && ports.Supervision == nil {
				refuse(s.SyntaxLocation, "trailing & with host job supervision")
			}
			switch c := s.Command.(type) {
			case commandsurface.SimpleCommand:
				if ports.Checks == nil && checkStatement(c) {
					refuse(c.SyntaxLocation, "verify written out in the submitted command")
				}
				if len(c.Words) == 0 || files.Sources != nil {
					return
				}
				if name, _ := commandsurface.StaticWordText(c.Words[0]); name == "source" {
					refuse(c.SyntaxLocation, "source -- PATH with a source capture owner")
				}
			case commandsurface.FunctionDeclaration:
				if controlBuiltin(c.Name) || c.Name == "source" {
					refuse(c.SyntaxLocation, "NAME() { ...; } with a non-reserved name")
				}
			}
		},
		Redirect: func(r commandsurface.ProgramRedirect) {
			switch r.Operator {
			case "<":
				if files.Input == nil || r.Descriptor == 1 || r.Descriptor == 2 {
					refuse(r.SyntaxLocation, "< with an input owner on descriptor 0")
				}
			case ">", ">>", "&>", "&>>":
				if files.Publication == nil || r.Descriptor == 0 {
					refuse(r.SyntaxLocation, "output redirection with a publication owner on descriptor 1 or 2")
				}
			}
		},
	})
	return err
}

// copiedDescriptor returns the descriptor that >& or <& copies.
func copiedDescriptor(r commandsurface.ProgramRedirect) int {
	text, _ := commandsurface.StaticWordText(r.Target)
	descriptor, _ := strconv.Atoi(text)
	return descriptor
}
