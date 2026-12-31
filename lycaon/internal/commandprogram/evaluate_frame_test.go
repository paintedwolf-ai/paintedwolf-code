package commandprogram

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestChildWildcardMatchesCountAgainstTheProgram(t *testing.T) {
	f := newEvalFixture(t)
	limit := expansionLimitsFixture(t).globMatches
	f.log.globs = memoryFiles{"": nil, "a": namedEntries("m", int(limit)), "b": namedEntries("m", 1)}
	ctx := t.Context()
	e := &evaluation{ports: f.ports, programName: "wildcards"}
	e.waits = newExecutionWaits(ctx, SystemClock(), nil, func(error) {})
	parent, closeParent, err := e.rootFrame(ctx)
	testutil.FailErr(t, "create parent frame", err)
	defer closeParent()
	child, closeChild, err := parent.isolate(ctx, nil)
	testutil.FailErr(t, "fork child frame", err)
	defer closeChild()
	fields, err := child.state.expander.ExpandFields(ctx, child.scope(), parsedWords(t, ": a/*")[1])
	testutil.FailErr(t, "expand child wildcard", err)
	if int64(len(fields)) != limit {
		t.Fatalf("child matched %d files, want %d", len(fields), limit)
	}
	_, err = parent.state.expander.ExpandFields(ctx, parent.scope(), parsedWords(t, ": b/*")[1])
	var refused *ExpansionError
	if !errors.As(err, &refused) || refused.Limit != "glob_matches" || refused.Maximum != limit {
		t.Fatalf("parent expansion past the shared match limit: %v", err)
	}
}

func TestIsolatedFrameRefusesPrefixAdmissionBeforeDispatchFork(t *testing.T) {
	const entryBytes = int64(variableBytes + len("NAME") + len("value"))
	for _, tc := range []struct {
		name     string
		capacity int64
	}{
		{"assignment", entryBytes - 1},
		{"export replacement", entryBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newEvalFixture(t)
			memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1, State: tc.capacity})
			testutil.FailErr(t, "create prefix admission memory", err)
			fixture.ports.Memory = memory
			evaluation := &evaluation{ports: fixture.ports, programName: "prefix"}
			evaluation.waits = newExecutionWaits(t.Context(), SystemClock(), nil, func(error) {})
			parent, closeParent, err := evaluation.rootFrame(t.Context())
			testutil.FailErr(t, "create parent frame", err)
			defer closeParent()
			parent.prefix = map[string]scalarAssignment{"NAME": {value: "value"}}
			child, release, err := parent.isolate(t.Context(), nil)
			if release != nil {
				defer release()
			}
			var refusal *toolcontract.ProgramMemoryLimitError
			if !errors.As(err, &refusal) || refusal.LimitID != toolcontract.MemoryAccountLimitID(toolcontract.MemoryAccountState) || child != nil || release != nil {
				t.Fatalf("prefix %s admitted a frame: child=%v release=%t err=%v", tc.name, child, release != nil, err)
			}
			if fixture.log.forks != 0 || memory.InUse().State != 0 {
				t.Fatalf("refused prefix escaped admission: forks=%d memory=%+v", fixture.log.forks, memory.InUse())
			}
		})
	}
}

// capturedSettlementRecorder observes the context at the actual execution port.
type capturedSettlementRecorder struct {
	admitted, settled context.Context
	identity          toolcontract.ExecutionIdentity
	settlements       int
}

func (r *capturedSettlementRecorder) ReachNode(context.Context, commandsurface.NodeID) error {
	return nil
}
func (r *capturedSettlementRecorder) BeginExecution(ctx context.Context, invocation toolcontract.OperationInvocation, _ string) error {
	r.admitted, r.identity = ctx, invocation.Identity
	return nil
}
func (r *capturedSettlementRecorder) SettleExecution(ctx context.Context, invocation toolcontract.OperationInvocation, record ChildRecord) error {
	r.settled = ctx
	if invocation.Identity != r.identity || record.Identity != r.identity {
		return errors.New("settlement identity changed")
	}
	r.settlements++
	return nil
}

func TestRecordedSettlementKeepsAdmissionMetadataAfterCancellation(t *testing.T) {
	fixture := newEvalFixture(t)
	recorder := &capturedSettlementRecorder{}
	fixture.ports.Executions = recorder
	limits, err := catalogEvaluationLimits()
	testutil.FailErr(t, "load execution settlement bounds", err)
	evaluation := &evaluation{ports: fixture.ports, limits: limits, programName: "recorded"}
	type operationKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), operationKey{}, "admitted-operation"))
	defer cancel()
	evaluation.waits = newExecutionWaits(ctx, SystemClock(), nil, func(error) {})
	frame, release, err := evaluation.rootFrame(ctx)
	testutil.FailErr(t, "create recorded frame", err)
	defer release()
	child, err := frame.beginRecorded(ctx, commandsurface.SyntaxLocation{ID: "node", Span: toolcontract.SourceSpan{Line: 1, Column: 1}}, ":")
	testutil.FailErr(t, "admit recorded execution", err)
	cancel()
	child.settle(t.Context(), ordinaryResult(0), nil)
	child.close(t.Context())
	if recorder.settlements != 1 || recorder.admitted.Err() == nil || recorder.settled == nil || recorder.settled.Err() != nil || recorder.settled.Done() != nil || recorder.settled.Value(operationKey{}) != "admitted-operation" {
		t.Fatalf("settlement lost captured context or once-only physical completion: settlements=%d admitted=%v settled=%v", recorder.settlements, recorder.admitted, recorder.settled)
	}
}

// substitutionRefuser fails to record the selected substitution occurrence.
type substitutionRefuser struct {
	*unitRecorder
	err      error
	rejectAt int
	mu       sync.Mutex
	seen     int
}

func (r *substitutionRefuser) BeginExecution(_ context.Context, _ toolcontract.OperationInvocation, command string) error {
	if command == "$()" {
		r.mu.Lock()
		r.seen++
		target := r.rejectAt
		if target <= 0 {
			target = 1
		}
		hit := r.seen == target
		r.mu.Unlock()
		if hit {
			return r.err
		}
	}
	return nil
}

// TestUnrecordedSubstitutionEndsTheProgram holds wherever a substitution can
// stand: what the host could not begin has no status a program could act on.
func TestUnrecordedSubstitutionEndsTheProgram(t *testing.T) {
	t.Parallel()
	for _, form := range []string{
		"echo @", "x=@", "x=(@)", "export x=@", "cat <<< @", "(( @ ))", "echo $(( @ ))", "echo ${x:-@}", "echo {@,b}",
		": | echo @", "echo @ | :",
		"[[ -n @ ]]", "[[ a == @ ]]", "[[ a =~ @ ]]", "[[ ! ( 1 -eq @ ) ]]", "[[ -f @ ]]", "[[ a || @ ]]; [[ -z a || -n @ ]]",
		"for x in @; do echo; done", "case @ in a) ;; esac", "case a in @) ;; esac", "if [[ -n @ ]]; then echo; fi",
		"( [[ -n @ ]] )", "f() { [[ -n @ ]]; }; f", "eval '[[ -n @ ]]'", "echo $([[ -n @ ]])",
	} {
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			f := newEvalFixture(t)
			unrecorded := errors.New("not recorded")
			program := strings.ReplaceAll(form, "@", "$(echo a)") + " || rm one; rm two"
			rejectAt := 1
			if strings.Contains(form, "$(") && !strings.Contains(form, "$((") {
				rejectAt = 2
			}
			refuser := &substitutionRefuser{unitRecorder: newUnitRecorder(program), err: unrecorded, rejectAt: rejectAt}
			f.ports.Executions = refuser
			_, err := f.run(t, t.Context(), program)
			if !errors.Is(err, unrecorded) {
				t.Errorf("the program ended with %v, want the recording error", err)
			}
			if refuser.seen < rejectAt {
				t.Errorf("saw %d substitutions, want at least %d", refuser.seen, rejectAt)
			}
			if calls := f.log.argv(); len(calls) != 0 {
				t.Errorf("it went on to run %q", calls)
			}
		})
	}
}

type unrecordedDispatch struct {
	Dispatch
	cancel context.CancelFunc
	cause  error
	calls  int
}

func (d *unrecordedDispatch) Invoke(ctx context.Context, req OperationRequest, _ Streams) (CallOutcome, error) {
	d.calls++
	result := toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: policycode.ApprovalDenied, EffectCertainty: toolcontract.EffectNone}
	if d.cancel != nil {
		d.cancel()
		result = toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}
	}
	return Produced(result, errors.Join(ctx.Err(), &ResultNotRecorded{
		ExecutionID: req.Invocation.Identity.ExecutionID, Result: result, Cause: d.cause,
	}))
}

func TestCancellationPreservesFailedReceipt(t *testing.T) {
	f := newEvalFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := &unrecordedDispatch{Dispatch: f.ports.Dispatch, cancel: cancel, cause: errors.New("receipt unavailable")}
	f.ports.Dispatch = d
	out, err := f.run(t, ctx, "cat input.txt || true; echo unexpected")
	if out.Stop == nil || out.Stop.Kind != StopInterrupted || d.calls != 1 || !errors.Is(err, context.Canceled) || !errors.Is(err, d.cause) {
		t.Fatalf("interruption with missing receipt: stop=%+v calls=%d err=%v", out.Stop, d.calls, err)
	}
}

func TestRefusalPreservesFailedReceipt(t *testing.T) {
	f := newEvalFixture(t)
	d := &unrecordedDispatch{Dispatch: f.ports.Dispatch, cause: errors.New("receipt unavailable")}
	f.ports.Dispatch = d
	out, err := f.run(t, t.Context(), "cat input.txt || true; echo unexpected")
	if out.Stop == nil || out.Stop.Kind != StopAuthority || out.Stop.Result.StopCode != policycode.ApprovalDenied || d.calls != 1 || !errors.Is(err, d.cause) {
		t.Fatalf("refusal with missing receipt: stop=%+v calls=%d err=%v", out.Stop, d.calls, err)
	}
}

func TestStatementFrameIsolationNoOutwardLeak(t *testing.T) {
	t.Run("break_and_continue_stay_scoped_to_loop", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `
			for a in 1 2; do
				for b in x y z; do
					if [[ $b == y ]]; then
						continue
					fi
					if [[ $b == z ]]; then
						break
					fi
					echo "$a:$b"
				done
				echo "after:$a"
			done
			echo "done"
		`)
		if err != nil {
			t.Fatalf("nested break/continue failed: %v", err)
		}
		if out.Status != 0 {
			t.Fatalf("status = %d, want 0", out.Status)
		}
		want := "1:x\nafter:1\n2:x\nafter:2\ndone\n"
		if got := f.stdout.String(); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("errexit_ignored_does_not_leak_past_negated_or_conditional", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `
			set -e
			! false
			if false; then echo nope; fi
			echo reached
			false
			echo leaked
		`)
		if err != nil {
			t.Fatalf("errexit run failed: %v", err)
		}
		if out.Status == 0 {
			t.Fatalf("status = 0, want nonzero from failing statement after negated/if")
		}
		if got := f.stdout.String(); got != "reached\n" {
			t.Fatalf("stdout = %q, want %q", got, "reached\n")
		}
	})

	t.Run("pipestatus_isolated_across_subshell_and_later_statements", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `
			false
			( echo "sub:${PIPESTATUS[0]}"; true; echo "sub_after:${PIPESTATUS[0]}" )
			echo "parent_after_sub:${PIPESTATUS[0]}"
			false | true
			echo "pipe:${PIPESTATUS[0]},${PIPESTATUS[1]}"
			true
			echo "single:${PIPESTATUS[0]}"
		`)
		if err != nil {
			t.Fatalf("pipestatus run failed: %v", err)
		}
		if out.Status != 0 {
			t.Fatalf("status = %d, want 0", out.Status)
		}
		want := "sub:1\nsub_after:0\nparent_after_sub:0\npipe:1,0\nsingle:0\n"
		if got := f.stdout.String(); got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("pipestatus_slice_not_aliased_by_later_single_status", func(t *testing.T) {
		f := newEvalFixture(t)
		vars, err := NewVariables(t.Context(), f.ports.Memory, "prog", nil, nil)
		if err != nil {
			t.Fatalf("NewVariables: %v", err)
		}
		vars.SetSinglePipeStatus(7)
		cloned, err := vars.Clone(t.Context())
		if err != nil {
			t.Fatalf("Clone: %v", err)
		}
		snap := vars.PipeStatus()
		vars.SetSinglePipeStatus(0)
		if len(snap) != 1 || snap[0] != 7 {
			t.Fatalf("earlier PipeStatus snapshot mutated to %v, want [7]", snap)
		}
		if got := cloned.PipeStatus(); len(got) != 1 || got[0] != 7 {
			t.Fatalf("cloned PipeStatus = %v, want [7]", got)
		}
	})

	t.Run("exit_trap_and_background_statement_do_not_leak_scope", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `
			trap 'echo trap_ran' EXIT
			echo bg_job &
			echo main_done
		`)
		if err != nil {
			t.Fatalf("trap/background run failed: %v", err)
		}
		if out.Status != 0 {
			t.Fatalf("status = %d, want 0", out.Status)
		}
		got := f.stdout.String()
		if !strings.Contains(got, "main_done\n") || !strings.Contains(got, "trap_ran\n") {
			t.Fatalf("stdout = %q, want both main_done and trap_ran", got)
		}
	})

	t.Run("fast_literal_field_respects_context_and_memory_limit", func(t *testing.T) {
		mem, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 16, State: 1024})
		if err != nil {
			t.Fatalf("NewProgramMemory: %v", err)
		}
		f := newEvalFixture(t)
		exp, err := NewWordExpander(ExpanderPorts{Substitutions: &evaluation{ports: f.ports}, Files: f.ports.Dispatch.Files().Globs, Memory: mem})
		if err != nil {
			t.Fatalf("NewWordExpander: %v", err)
		}
		word := commandsurface.DeferredWord{Parts: []commandsurface.WordNode{commandsurface.LiteralPart{Value: "hello"}}}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := exp.ExpandFields(canceled, nil, word); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled ExpandFields err = %v, want context.Canceled", err)
		}
		if _, err := exp.ExpandFields(t.Context(), nil, word); err == nil {
			t.Fatalf("expected working memory limit error for tiny ProgramMemory")
		}
	})
}
