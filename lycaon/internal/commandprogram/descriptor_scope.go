package commandprogram

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// descriptorFrame records actual endpoint replacement. An enclosing redirect
// must not replace a pipe or substitution endpoint created inside its scope.
type descriptorFrame struct {
	streams     Streams
	wait        *ExecutionWait
	generations [10]uint64
	scope       *descriptorScope
}

func (d *descriptorFrame) setStdin(r io.Reader) {
	d.streams.SetReader(0, r)
	d.generations[0]++
}
func (d *descriptorFrame) setWriter(fd int, w io.Writer) {
	d.streams.SetWriter(fd, w)
	if fd >= 0 && fd < len(d.generations) {
		d.generations[fd]++
	}
}
func (d descriptorFrame) PrepareStreams(ctx context.Context) (Streams, error) {
	streams := d.streams
	if d.scope == nil {
		return streams.WithActivity(d.wait), nil
	}
	parent := d
	parent.scope = d.scope.base.scope
	var parentErr error
	streams, parentErr = parent.PrepareStreams(ctx)
	if parentErr != nil {
		return Streams{}, parentErr
	}
	if !d.inherits(d.scope) {
		return streams.WithActivity(d.wait), nil
	}
	bound, err := d.scope.open(ctx)
	if err != nil {
		return Streams{}, err
	}
	for fd, changed := range d.scope.changed {
		if !changed || d.generations[fd] != d.scope.base.generations[fd] {
			continue
		}
		if bound.hasReader(fd) {
			streams.SetReader(fd, bound.Reader(fd))
		} else if bound.hasWriter(fd) {
			streams.SetWriter(fd, bound.Writer(fd))
		}
	}
	return streams.WithActivity(d.wait), nil
}

// redirected reports that a redirect around this place replaces fd.
func (d descriptorFrame) redirected(fd int) bool {
	for scope := d.scope; scope != nil; scope = scope.base.scope {
		if scope.changed[fd] && d.generations[fd] == scope.base.generations[fd] {
			return true
		}
	}
	return false
}

// settled reports that every file redirected around this place is open.
func (d descriptorFrame) settled() bool {
	for scope := d.scope; scope != nil; scope = scope.base.scope {
		if d.inherits(scope) && !scope.ready.Load() {
			return false
		}
	}
	return true
}

// refused reports that a file redirected around this place could not be opened.
func (d descriptorFrame) refused() bool {
	for scope := d.scope; scope != nil; scope = scope.base.scope {
		if d.inherits(scope) && scope.refused.Load() {
			return true
		}
	}
	return false
}

func (d descriptorFrame) inherits(scope *descriptorScope) bool {
	for fd, changed := range scope.changed {
		if changed && d.generations[fd] == scope.base.generations[fd] {
			return true
		}
	}
	return false
}

func (d descriptorFrame) CheckOutputAdmission(ctx context.Context) error {
	if d.scope == nil {
		return nil
	}
	parent := d
	parent.scope = d.scope.base.scope
	if err := parent.CheckOutputAdmission(ctx); err != nil {
		return err
	}
	if !d.inherits(d.scope) {
		return nil
	}
	return d.scope.checkOutputs(ctx)
}

// pending reports descriptor work that must cross admission before local state
// changes. Already opened endpoints do not make a local assignment an I/O child.
func (d descriptorFrame) pending() bool {
	for scope := d.scope; scope != nil; scope = scope.base.scope {
		if !scope.opened.Load() && scope.needsAdmission() && d.inherits(scope) {
			return true
		}
	}
	return false
}

func isNullRedirectTarget(v string) bool {
	return v == "/dev/null" || strings.EqualFold(v, "NUL")
}

func (s *descriptorScope) needsAdmission() bool {
	for _, plan := range s.plans {
		switch plan.redirect.Operator {
		case "<<", "<<-", "<<<", ">&", "<&":
			continue
		default:
			if plan.target.ProcessSubstitution() == nil && isNullRedirectTarget(plan.target.Value) {
				continue
			}
			return true
		}
	}
	return false
}

// RequiredEffects describes the descriptors this reached endpoint inherits.
func (d descriptorFrame) RequiredEffects() toolcontract.CommandEffects {
	endpoints := d.endpointEffects()
	var effects toolcontract.CommandEffects
	for fd := 1; fd < len(endpoints); fd++ {
		effects |= endpoints[fd]
	}
	for scope := d.scope; scope != nil; scope = scope.base.scope {
		if !scope.opened.Load() && d.inherits(scope) {
			effects |= scope.openingEffects
		}
	}
	return effects
}

// InputFiles names the files that statement's unopened scope will read.
func (d descriptorFrame) InputFiles(statement commandsurface.NodeID) []string {
	if d.scope == nil || d.scope.statementID != statement || d.scope.opened.Load() {
		return nil
	}
	var files []string
	for _, plan := range d.scope.plans {
		if plan.redirect.Operator == "<" && plan.target.ProcessSubstitution() == nil && !isNullRedirectTarget(plan.target.Value) {
			files = append(files, plan.target.Value)
		}
	}
	return files
}

func (d descriptorFrame) endpointEffects() [10]toolcontract.CommandEffects {
	var effects [10]toolcontract.CommandEffects
	var selected [10]bool
	for scope := d.scope; scope != nil; scope = scope.base.scope {
		for fd, changed := range scope.changed {
			if changed && d.generations[fd] == scope.base.generations[fd] && !selected[fd] {
				effects[fd] = scope.writes[fd]
				selected[fd] = true
			}
		}
	}
	return effects
}

type descriptorPlan struct {
	redirect commandsurface.ProgramRedirect
	target   Field
	body     string
	// origins is where the content of target and body came from.
	origins ContentOrigins
}

// descriptorScope owns one statement's pre-expanded descriptor plan and staged
// resources. Its opening is deferred to an admitted operation; its closing is
// still the lexical statement's existing publication boundary.
type descriptorScope struct {
	ownerCtx       context.Context
	frame          frame
	base           descriptorFrame
	plans          []descriptorPlan
	changed        [10]bool
	writes         [10]toolcontract.CommandEffects
	openingEffects toolcontract.CommandEffects
	statementID    commandsurface.NodeID
	lifetime       sync.Mutex
	users          int
	eligible       bool
	once           sync.Once
	admission      sync.Once
	admissionErr   error
	opened         atomic.Bool
	ready          atomic.Bool
	refused        atomic.Bool
	prevented      bool
	streams        Streams
	staged         []*stagedRedirect
	err            error
	inputs         []*sharedInput
	input          InputRedirection
	reader         Fields
	readerStreams  toolcontract.CommandEffects
	output         OutputPublication
	releases       []func()
}

func (s *descriptorScope) prepare(ctx context.Context, f *frame, statement commandsurface.Statement) (bool, error) {
	s.ownerCtx = ctx
	s.users, s.eligible = 1, true
	s.statementID = statement.ID
	s.frame = *f
	files := f.state.dispatch.Files()
	s.input, s.output = files.Input, files.Publication
	release, err := f.e.ports.Memory.ReserveProgramState(ctx, 2048+int64(len(statement.Redirects))*512)
	if err != nil {
		return true, err
	}
	s.releases = make([]func(), 0, len(statement.Redirects)+1)
	s.releases = append(s.releases, release)
	s.plans = make([]descriptorPlan, 0, len(statement.Redirects))
	s.inputs = make([]*sharedInput, 0, len(statement.Redirects))
	s.staged = make([]*stagedRedirect, 0, len(statement.Redirects))
	prepared := false
	defer func() {
		if !prepared {
			for _, release := range s.releases {
				release()
			}
			s.releases = nil
		}
	}()
	s.base = f.io
	s.writes = s.base.endpointEffects()
	s.frame.publish = newEligibility()
	for _, r := range statement.Redirects {
		plan := descriptorPlan{redirect: r}
		// A redirect's words reach the command only as the text it is fed.
		taken := f.state.vars.taken
		f.state.vars.taken = f.written
		switch r.Operator {
		case ">&", "<&":
		case "<<", "<<-", "<<<":
			prevented, err := f.expanding(ctx, r.SyntaxLocation, func(scope *frame) error {
				var err error
				plan.body, err = scope.state.expander.ExpandDocument(ctx, scope.scope(), r)
				if err == nil && secretmatch.ContainsMalformedReferenceToken(plan.body) {
					err = &ExpansionError{
						Code:     policycode.SecretReferenceMalformed,
						Span:     r.Span,
						Expected: "a document with complete secret references",
						Field:    r.Operator,
					}
				}
				return err
			})
			if prevented || err != nil {
				return true, err
			}
		default:
			prevented, err := f.expanding(ctx, r.SyntaxLocation, func(scope *frame) error {
				var err error
				plan.target, err = scope.state.expander.ExpandScalarField(ctx, scope.scope(), r.Target)
				if err == nil && (HoldsSecretMark(plan.target.Value) || secretmatch.ContainsReferenceToken(plan.target.Value) || secretmatch.ContainsMalformedReferenceToken(plan.target.Value)) {
					err = &ExpansionError{
						Code:        policycode.SecretReferenceOutsideSink,
						Span:        r.Span,
						Expected:    "a redirect target without a managed secret reference",
						Field:       r.Operator,
						SecretPlace: "redirect",
					}
				}
				return err
			})
			if prevented || err != nil {
				return true, err
			}
		}
		plan.origins, f.state.vars.taken = f.state.vars.taken, taken
		// Expansion owns construction; retain its completed value before storing it.
		release, err := f.e.ports.Memory.ReserveProgramState(ctx, int64(len(plan.target.Value)+len(plan.body)))
		if err != nil {
			return true, err
		}
		s.releases = append(s.releases, release)
		s.plans = append(s.plans, plan)
		mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
		fd := redirectDescriptor(r)
		switch r.Operator {
		case ">", ">>":
			if plan.target.ProcessSubstitution() == nil && !isNullRedirectTarget(plan.target.Value) {
				s.openingEffects |= mutation
				if fd >= 0 && fd < len(s.writes) {
					s.writes[fd] = mutation
				}
			}
		case "&>", "&>>":
			if plan.target.ProcessSubstitution() == nil && !isNullRedirectTarget(plan.target.Value) {
				s.openingEffects |= mutation
				s.writes[1], s.writes[2] = mutation, mutation
			}
		case ">&":
			src := copiedDescriptor(r)
			if fd >= 0 && fd < len(s.writes) && src >= 0 && src < len(s.writes) {
				s.writes[fd] = s.writes[src]
			}
		}
		switch r.Operator {
		case "&>", "&>>":
			s.changed[1], s.changed[2] = true, true
		default:
			if fd >= 0 && fd < len(s.changed) {
				s.changed[fd] = true
			}
		}
	}
	f.io.scope = s
	f.publish = s.frame.publish
	prepared = true
	return false, nil
}
func (s *descriptorScope) checkOutputs(ctx context.Context) error {
	checker, ok := s.output.(OutputPreflight)
	if !ok {
		return nil
	}
	s.admission.Do(func() {
		for _, plan := range s.plans {
			switch plan.redirect.Operator {
			case ">", ">>", "&>", "&>>":
				if plan.target.ProcessSubstitution() != nil || isNullRedirectTarget(plan.target.Value) {
					continue
				}
				inv := NextExecution(s.frame.parent, string(plan.redirect.ID), plan.redirect.Span)
				s.admissionErr = checker.CheckOutput(ctx, OutputDestination{Invocation: inv, Redirect: plan.redirect, Target: plan.target, Check: s.frame.judged, Marks: s.frame.e.ports.SecretMarks})
				if s.admissionErr != nil {
					s.refused.Store(true)
					s.admissionErr = errors.Join(s.admissionErr, s.frame.reachPart(ctx, plan.redirect.SyntaxLocation))
					return
				}
			}
		}
	})
	return s.admissionErr
}

func (s *descriptorScope) open(ctx context.Context) (Streams, error) {
	if !s.opened.Load() && ctx.Err() != nil {
		return Streams{}, ctx.Err()
	}
	s.once.Do(func() {
		s.opened.Store(true)
		defer func() {
			s.ready.Store(s.err == nil)
			s.refused.Store(s.err != nil)
		}()
		openCtx := s.ownerCtx
		if openCtx == nil || openCtx.Err() != nil {
			openCtx = ctx
		}
		streams, err := s.base.PrepareStreams(openCtx)
		if err != nil {
			s.err = err
			return
		}
		g := s.frame
		g.io = descriptorFrame{streams: streams}
		for _, plan := range s.plans {
			r := plan.redirect
			if s.err = g.reachPart(openCtx, r.SyntaxLocation); s.err != nil {
				return
			}
			if r.Operator == "<<" || r.Operator == "<<-" || r.Operator == "<<<" {
				in := newSharedInput(originInput{Reader: strings.NewReader(plan.body), origins: plan.origins}, nil)
				s.inputs = append(s.inputs, in)
				g.io.streams.SetReader(redirectDescriptor(r), in)
				continue
			}
			out, failed, err := s.bind(openCtx, &g, r, plan.target)
			if out != nil {
				s.staged = append(s.staged, out)
			}
			if err != nil || failed {
				s.err = err
				if s.err == nil {
					s.err = &descriptorOpenFailure{Status: g.state.control.Status()}
				}
				return
			}
		}
		s.streams = g.io.streams
	})
	return s.streams, s.err
}

// closeEndpoints closes opened inputs and process-substitution writers before
// waiting on process substitutions to finish.
func (s *descriptorScope) closeEndpoints() {
	for _, input := range s.inputs {
		_ = input.closeScope()
	}
	s.inputs = nil
	for _, out := range s.staged {
		if ps, ok := out.output.(*procSubstStagedOutput); ok {
			_ = ps.closeOnce()
		}
	}
}

// retain keeps inherited descriptors alive while a supervised child uses them.
func (d descriptorFrame) retain() func(context.Context, bool) error {
	var scopes []*descriptorScope
	for scope := d.scope; scope != nil; scope = scope.base.scope {
		scope.lifetime.Lock()
		scope.users++
		scope.lifetime.Unlock()
		scopes = append(scopes, scope)
	}
	return func(ctx context.Context, eligible bool) error {
		var first error
		for _, scope := range scopes {
			if err := scope.finish(ctx, eligible); err != nil && first == nil {
				first = err
			}
		}
		return first
	}
}

func (s *descriptorScope) finish(ctx context.Context, publish bool) error {
	s.lifetime.Lock()
	s.eligible = s.eligible && publish
	s.users--
	ready, eligible := s.users == 0, s.eligible
	s.lifetime.Unlock()
	if !ready {
		return nil
	}
	defer func() {
		for _, release := range s.releases {
			release()
		}
		s.releases = nil
	}()
	defer func() {
		for _, input := range s.inputs {
			_ = input.closeScope()
		}
	}()
	var first error
	for _, out := range s.staged {
		_, stopped := s.frame.state.latch.Stop()
		if err := out.finish(ctx, eligible && first == nil && !stopped && s.frame.publish.eligible()); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// descriptorOpenFailure retains an ordinary redirect status without running the
// producer. It is not a permission decision or a host stop.
type descriptorOpenFailure struct {
	Status      int
	Cause       error
	ExecutionID string
}

func (e *descriptorOpenFailure) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return strconv.Itoa(e.Status)
}
func (e *descriptorOpenFailure) ProducerResult() toolcontract.ProducerResult {
	res := ordinaryResult(e.Status)
	if e.ExecutionID != "" {
		res.Evidence = toolcontract.OperationEvidence{Kind: toolcontract.RedirectOpenFailed, EvidenceRef: e.ExecutionID}
	}
	return res
}

// descriptorStopFailure wraps a redirect host stop so the unrun producer
// records the redirect's execution ID while preserving the underlying stop error.
type descriptorStopFailure struct {
	Cause       error
	ExecutionID string
}

func (e *descriptorStopFailure) Error() string { return e.Cause.Error() }
func (e *descriptorStopFailure) Unwrap() error { return e.Cause }
func (e *descriptorStopFailure) ProducerResult() toolcontract.ProducerResult {
	res := ownerResult(e.Cause)
	if e.ExecutionID != "" {
		res.Evidence = toolcontract.OperationEvidence{Kind: toolcontract.RedirectOpenFailed, EvidenceRef: e.ExecutionID}
	}
	return res
}

// settle either defers an eligible redirect scope to an enclosing pipeline
// fence or finishes it immediately with publication or abandonment.
func (d *descriptorScope) settle(ctx context.Context, eligible bool, pipelineRedirects *[]*descriptorScope) error {
	if eligible && pipelineRedirects != nil {
		*pipelineRedirects = append(*pipelineRedirects, d)
		return nil
	}
	if !eligible {
		ctx = context.WithoutCancel(ctx)
	}
	return d.finish(ctx, eligible)
}
