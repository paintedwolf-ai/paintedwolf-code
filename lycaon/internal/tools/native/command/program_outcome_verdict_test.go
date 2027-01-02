//go:build unix

package command_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/literal"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func newVerdictFixture(t *testing.T, declared string) *checkFixture {
	t.Helper()
	f := &checkFixture{
		Fixture: programtest.New(t, programtest.Options{Tools: []string{"grep", "rg"}}),
		out:     &tools.ToolInvocationOut{},
	}
	testutil.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(f.Dir, "file.txt"), []byte("alpha\nbeta\n"), 0o644))
	searchOwners, err := search.NewOwners(native.ExecutionRevisions{Boundary: f.Boundary}, f.Recorder, nil)
	testutil.FailErr(t, "create native search owners", err)
	literalOwners, err := literal.NewOwners(native.ExecutionRevisions{Boundary: f.Boundary}, f.Recorder)
	testutil.FailErr(t, "create native literal owners", err)
	f.Runtime.Owners = func(_ tools.ToolContext, _ *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		grep := *searchOwners
		grep.Revisions.Memory, grep.Admission = memory, admission
		lit := literalOwners.ForProgram(memory)
		prepareSearch := func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := grep.Prepare(ctx, paths, dispatch, request)
			if err != nil {
				return command.NativePrepared{}, err
			}
			return command.NativePrepared{Mode: prepared.Mode(), Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
		}
		prepareLit := func(_ context.Context, paths *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := lit.Prepare(paths, request)
			if err != nil {
				return command.NativePrepared{}, err
			}
			return command.NativePrepared{Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
		}
		return command.ProgramOwners{Natives: map[string]command.NativeOperation{
			"grep": {Tool: "grep", Prepare: prepareSearch},
			"rg":   {Tool: "rg", Prepare: prepareSearch},
			"head": {Tool: "read", Prepare: prepareLit},
			"cat":  {Tool: "read", Prepare: prepareLit},
		}}, nil
	}
	f.Runtime.DeclaredCommand = func(string) string { return declared }
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = f.out }
	return f
}

// TestProgramVerdictLostFailures verifies that a program fails iff its own
// status is nonzero or an unhandled failure inside it was lost (not dealt with
// by conditions/negation/&&/||, not a catalog "nothing found" comparison exit,
// and not a consumer-closed pipe).
func TestProgramVerdictLostFailures(t *testing.T) {
	cases := []struct {
		name    string
		source  string
		status  int
		verdict string
	}{
		// Dealt with by the program: conditions, !, left side of && and ||.
		{
			name:    "test missing or fallback before check",
			source:  "test -f missing || external -- /bin/sh -c 'exit 0'; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "if grep condition before check",
			source:  "if grep -q absent file.txt; then printf yes; fi; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "if external failing condition before check",
			source:  "if external -- /bin/sh -c 'exit 1'; then printf yes; fi; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "negated grep and check",
			source:  "! grep -q TODO file.txt && printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "negated external and check",
			source:  "! external -- /bin/sh -c 'exit 1' && printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "while negated condition polling until ready before check",
			source:  "while ! test -f ready; do external -- /bin/sh -c ': > ready'; done; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "cmd or true before check",
			source:  "external -- /bin/sh -c 'exit 1' || true; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "failure inside function called in condition before check",
			source:  "f() { external -- /bin/sh -c 'exit 1'; }; if f; then printf yes; fi; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "handled subshell before check",
			source:  "(external -- /bin/sh -c 'exit 1') || true; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "set -e with handled failure before check",
			source:  "set -e; external -- /bin/sh -c 'exit 1' || true; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},

		// Catalog "nothing found" comparison exits (status 1).
		{
			name:    "rg nothing found before check",
			source:  "rg TODO file.txt; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "grep nothing found before check",
			source:  "grep absent file.txt; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "piped grep nothing found before check",
			source:  "printf 'needle\\n' | grep absent; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},

		// Consumer-closed pipe and clean pipelines.
		{
			name:    "all stages succeed",
			source:  "true | cat; printf sep; true | cat",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "consumer closed early is not a failure",
			source:  "external -- /usr/bin/yes y | head -1; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},

		// Mixed benign exits in front of a passing check.
		{
			name:    "mixed handled nothing-found and consumer-closed before check",
			source:  "test -f missing || true; rg TODO file.txt; external -- /usr/bin/yes y | head -1; printf ok",
			status:  0,
			verdict: api.SourceVerdictPassed,
		},

		// Lost failures and nonzero program exits.
		{
			name:    "earlier pipeline failure masked by cat and later success",
			source:  "external -- /bin/sh -c 'exit 1' | cat; printf sep; true | cat",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "false or false still fails with nonzero status",
			source:  "false || false",
			status:  1,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "false or false before check loses right-hand failure",
			source:  "false || false; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "unhandled builtin false before check",
			source:  "false; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "unhandled failure inside function called outside condition",
			source:  "f() { external -- /bin/sh -c 'exit 1'; true; }; f; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "function ending nonzero from handled child is itself unhandled",
			source:  "f() { false && true; }; f; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "unhandled failure inside subshell whose last command passes",
			source:  "(external -- /bin/sh -c 'exit 1'; true); printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "unhandled failing subshell before check",
			source:  "(external -- /bin/sh -c 'exit 1'); printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "subshell ending nonzero from handled child is itself unhandled",
			source:  "(false && true); printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "loop body whose last round passes",
			source:  "for x in 1 0; do external -- /bin/sh -c \"exit $x\"; done; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "set -e exits on unhandled failure",
			source:  "set -e; external -- /bin/sh -c 'exit 1'; printf ok",
			status:  1,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "lost external failure piped into nothing-found grep",
			source:  "external -- /bin/sh -c 'exit 1' | grep absent; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "mixed benign exits plus one lost failure before check",
			source:  "test -f missing || true; rg TODO file.txt; external -- /bin/sh -c 'exit 1'; external -- /usr/bin/yes y | head -1; printf ok",
			status:  0,
			verdict: api.SourceVerdictFailed,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newVerdictFixture(t, c.source)
			raw, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": c.source},
				(&command.CommandTool{Programs: f.Runtime, Runner: hostcmd.NewRunner(), DeclaredCommand: f.Runtime.DeclaredCommand}).Run)
			testutil.FailErr(t, "run "+c.name, err)
			var result command.ProgramOutcome
			testutil.FailErr(t, "decode "+c.name, json.Unmarshal([]byte(raw), &result))
			if result.Status != c.status {
				t.Fatalf("status = %d, want %d (result=%+v)", result.Status, c.status, result)
			}
			if result.Outcome != c.verdict {
				t.Errorf("outcome = %q, want %q (nonzero=%d omitted=%d)", result.Outcome, c.verdict, len(result.NonzeroExecutions), result.OmittedNonzeroExecutions)
			}
			if result.Verification == nil || result.Verification.Verdict != c.verdict {
				t.Errorf("verification = %+v, want verdict %q", result.Verification, c.verdict)
			}
			if run := f.out.SourceRun; run == nil || run.Verdict != c.verdict {
				t.Errorf("source run = %+v, want verdict %q", run, c.verdict)
			}
		})
	}
}

type signalingRuns struct {
	ch chan tools.SourceRunCapture
}

func (r *signalingRuns) RecordSourceRunEvidence(_ context.Context, _ string, _ *api.Session, tool string, run tools.SourceRunCapture) {
	if tool == "command" {
		r.ch <- run
	}
}

type staticSessionOwner struct {
	session *api.Session
}

func (s staticSessionOwner) Get(_ context.Context, _ string) (*api.Session, error) {
	return s.session, nil
}

// TestDelayedVerificationHookDetachedJobs verifies that a detached & job's
// lost failure settles the program verdict as failed, while a handled failure
// or nothing-found exit inside a detached & job settles as passed.
func TestDelayedVerificationHookDetachedJobs(t *testing.T) {
	cases := []struct {
		name    string
		source  string
		verdict string
	}{
		{
			name:    "detached job fails",
			source:  "external -- /bin/sh -c 'exit 1' & printf ok",
			verdict: api.SourceVerdictFailed,
		},
		{
			name:    "detached job handles its failure",
			source:  "(external -- /bin/sh -c 'exit 1' || true) & printf ok",
			verdict: api.SourceVerdictPassed,
		},
		{
			name:    "detached job with nothing-found search",
			source:  "(rg TODO file.txt; true) & printf ok",
			verdict: api.SourceVerdictPassed,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newVerdictFixture(t, c.source)
			runs := &signalingRuns{ch: make(chan tools.SourceRunCapture, 1)}
			f.Runtime.SourceRuns = runs
			f.Runtime.Sessions = staticSessionOwner{session: &api.Session{ID: f.Session}}
			raw, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": c.source},
				(&command.CommandTool{Programs: f.Runtime, Runner: hostcmd.NewRunner(), DeclaredCommand: f.Runtime.DeclaredCommand}).Run)
			testutil.FailErr(t, "run "+c.name, err)
			var result command.ProgramOutcome
			testutil.FailErr(t, "decode "+c.name, json.Unmarshal([]byte(raw), &result))
			if result.Status != 0 {
				t.Fatalf("foreground status = %d, want 0", result.Status)
			}
			// Either the & job already finished before the foreground returned,
			// or it settles asynchronously through delayedVerificationHook.
			if f.out.SourceRun != nil {
				if f.out.SourceRun.Verdict != c.verdict {
					t.Fatalf("inline source run verdict = %q, want %q", f.out.SourceRun.Verdict, c.verdict)
				}
				return
			}
			select {
			case got := <-runs.ch:
				if got.Verdict != c.verdict {
					t.Fatalf("delayed source run verdict = %q, want %q (run=%+v)", got.Verdict, c.verdict, got)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for delayed verification settlement of %q", c.source)
			}
		})
	}
}
