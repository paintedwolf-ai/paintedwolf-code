//go:build darwin || linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRegexContractRecordsAgreeWithTextSearch(t *testing.T) {
	catalog, err := loadLanguageCatalog(filepath.Join("..", ".."))
	testutil.FailErr(t, "load catalog", err)
	contract, err := decodeRegexContract(catalog.Contracts["regex"])
	testutil.FailErr(t, "decode regex contract", err)
	limits, err := textsearch.CatalogLimits()
	testutil.FailErr(t, "catalog regex limits", err)

	if err := replayRegexContract(t.Context(), contract, limits); err != nil {
		t.Fatalf("regex contract replay failed: %v", err)
	}

	// Negative control: altering a declared match must fail replay.
	driftedMatch := contract
	driftedMatch.PositiveCases = slices.Clone(contract.PositiveCases)
	driftedMatch.PositiveCases[1].Matches = []string{"43"}
	if err := replayRegexContract(t.Context(), driftedMatch, limits); err == nil {
		t.Fatal("drifted regex positive_cases match was accepted")
	}

	// Negative control: altering a declared rejection code must fail replay.
	driftedCode := contract
	driftedCode.NegativeCases = slices.Clone(contract.NegativeCases)
	driftedCode.NegativeCases[0].Code = policycode.GrepRegexInvalid.String()
	if err := replayRegexContract(t.Context(), driftedCode, limits); err == nil {
		t.Fatal("drifted regex negative_cases code was accepted")
	}
}

func replayRegexContract(ctx context.Context, contract regexContract, limits textsearch.Limits) error {
	for i, tc := range contract.PositiveCases {
		m, err := textsearch.Compile(ctx, textsearch.Spec{
			Patterns: []string{tc.Pattern},
			Dialect:  textsearch.Perl,
		}, limits)
		if err != nil {
			return fmt.Errorf("positive_cases[%d] %q compile: %w", i, tc.Pattern, err)
		}
		var got []string
		input := []byte(tc.Input)
		if err := m.Each(ctx, input, func(span textsearch.Span) error {
			got = append(got, string(input[span.Start:span.End]))
			return nil
		}); err != nil {
			return fmt.Errorf("positive_cases[%d] %q match: %w", i, tc.Pattern, err)
		}
		if !slices.Equal(got, tc.Matches) {
			return fmt.Errorf("positive_cases[%d] %q on %q: got matches %q, want %q", i, tc.Pattern, tc.Input, got, tc.Matches)
		}
	}

	for i, tc := range contract.NegativeCases {
		_, err := textsearch.Compile(ctx, textsearch.Spec{
			Patterns: []string{tc.Pattern},
			Dialect:  textsearch.Perl,
		}, limits)
		var pe *textsearch.PatternError
		if !errors.As(err, &pe) {
			return fmt.Errorf("negative_cases[%d] %q: want PatternError %s, got %w", i, tc.Pattern, tc.Code, err)
		}
		if pe.Code.String() != tc.Code {
			return fmt.Errorf("negative_cases[%d] %q: got code %s, want %s", i, tc.Pattern, pe.Code, tc.Code)
		}
	}

	for i, tc := range contract.ResourceCases {
		if tc.ExpectedDiagnostic == "" {
			if tc.InjectHostWorkSteps != limits.WorkSteps {
				return fmt.Errorf("resource_cases[%d] %s: inject_host_work_steps=%d, want catalog regex_work_steps=%d", i, tc.ID, tc.InjectHostWorkSteps, limits.WorkSteps)
			}
			stepped := limits
			stepped.WorkSteps = 1 << 14
			m, err := textsearch.Compile(ctx, textsearch.Spec{Patterns: []string{"b"}, Dialect: textsearch.Extended}, stepped)
			if err != nil {
				return fmt.Errorf("resource_cases[%d] %s compile: %w", i, tc.ID, err)
			}
			at := []byte(strings.Repeat("a", int(stepped.WorkSteps)-1))
			if _, ok, err := m.Select(ctx, at); err != nil || ok {
				return fmt.Errorf("resource_cases[%d] %s at ceiling: ok=%v err=%w", i, tc.ID, ok, err)
			}
			continue
		}
		if tc.InjectHostWorkSteps != limits.WorkSteps+1 {
			return fmt.Errorf("resource_cases[%d] %s: inject_host_work_steps=%d, want %d", i, tc.ID, tc.InjectHostWorkSteps, limits.WorkSteps+1)
		}
		if tc.ExpectedDiagnostic != policycode.GrepMatchBudget.String() {
			return fmt.Errorf("resource_cases[%d] %s: expected_diagnostic=%q, want %s", i, tc.ID, tc.ExpectedDiagnostic, policycode.GrepMatchBudget)
		}
		m, err := textsearch.Compile(ctx, textsearch.Spec{Patterns: []string{`^(a*)*b$`}, Dialect: textsearch.Perl}, limits)
		if err != nil {
			return fmt.Errorf("resource_cases[%d] %s compile: %w", i, tc.ID, err)
		}
		catastrophic := []byte(strings.Repeat("a", 40) + "bc" + strings.Repeat("a", 40))
		_, _, err = m.Select(ctx, catastrophic)
		var budget *textsearch.BudgetError
		if !errors.As(err, &budget) || budget.Resource != "regex_work_steps" {
			return fmt.Errorf("resource_cases[%d] %s over ceiling: want regex_work_steps BudgetError, got %w", i, tc.ID, err)
		}
	}
	return nil
}

func TestSedContractFixturesAgreeWithTextUtil(t *testing.T) {
	catalog, err := loadLanguageCatalog(filepath.Join("..", ".."))
	testutil.FailErr(t, "load catalog", err)
	contract, err := decodeSedContract(catalog.Contracts["sed"])
	testutil.FailErr(t, "decode sed contract", err)

	if err := replaySedContract(t, contract); err != nil {
		t.Fatalf("sed contract replay failed: %v", err)
	}

	// Negative control: altering an in-place accepted_output must fail replay.
	drifted := contract
	drifted.Fixtures = slices.Clone(contract.Fixtures)
	mutated := false
	for i := range drifted.Fixtures {
		if drifted.Fixtures[i].AcceptedOutput != "" {
			drifted.Fixtures[i].AcceptedOutput = drifted.Fixtures[i].Input
			mutated = true
			break
		}
	}
	if !mutated {
		t.Fatal("sed contract contains no in-place fixture to mutate")
	}
	if err := replaySedContract(t, drifted); err == nil {
		t.Fatal("drifted sed accepted_output was accepted")
	}
}

func replaySedContract(t *testing.T, contract sedContract) error {
	t.Helper()
	for i, fixture := range contract.Fixtures {
		h := newSedReplayHarness(t)
		h.seed("input", fixture.Input)
		res := h.run(fixture.Program)
		disk := h.read("input")
		switch {
		case fixture.Code != "":
			reject := toolrejection.AsToolReject(res.err)
			if reject == nil || reject.Code.String() != fixture.Code || res.result.Terminal != toolcontract.ProducerRefused || res.result.StopCode.String() != fixture.Code {
				return fmt.Errorf("fixtures[%d] %q: got result=%+v err=%w, want refusal %s", i, fixture.Program, res.result, res.err, fixture.Code)
			}
			if disk != fixture.Input {
				return fmt.Errorf("fixtures[%d] %q: refused command modified input to %q", i, fixture.Program, disk)
			}
		case fixture.AcceptedOutput != "":
			if res.err != nil || res.result.Status != 0 || res.result.Terminal != toolcontract.ProducerCompleted || res.stdout != "" {
				return fmt.Errorf("fixtures[%d] %q: got stdout=%q stderr=%q result=%+v err=%w", i, fixture.Program, res.stdout, res.stderr, res.result, res.err)
			}
			if disk != fixture.AcceptedOutput {
				return fmt.Errorf("fixtures[%d] %q: ./input=%q, want accepted_output=%q", i, fixture.Program, disk, fixture.AcceptedOutput)
			}
		default:
			if res.err != nil || res.result.Status != 0 || res.result.Terminal != toolcontract.ProducerCompleted || res.stdout != fixture.Stdout {
				return fmt.Errorf("fixtures[%d] %q: got stdout=%q stderr=%q result=%+v err=%w, want stdout=%q", i, fixture.Program, res.stdout, res.stderr, res.result, res.err, fixture.Stdout)
			}
			if disk != fixture.Input {
				return fmt.Errorf("fixtures[%d] %q: read-only command modified ./input to %q", i, fixture.Program, disk)
			}
		}
	}
	return nil
}

type sedReplayPinLog struct {
	executions map[string][]toolcontract.ExecutionRevision
}

func (l *sedReplayPinLog) AppendRevisionPin(_ context.Context, execution string, pin toolcontract.ExecutionRevision) error {
	if err := pin.Validate(); err != nil {
		return err
	}
	if execution == "" {
		return io.ErrUnexpectedEOF
	}
	if l.executions == nil {
		l.executions = map[string][]toolcontract.ExecutionRevision{}
	}
	l.executions[execution] = append(l.executions[execution], pin)
	return nil
}

type sedReplaySpillQuota struct {
	maximum, used int64
}

func (q *sedReplaySpillQuota) NewSpillHold() tooloutput.SpillHold {
	return &sedReplaySpillHold{quota: q}
}

type sedReplaySpillHold struct {
	quota    *sedReplaySpillQuota
	releases []func()
}

func (h *sedReplaySpillHold) ReserveSpill(ctx context.Context, n int64) error {
	rel, err := h.quota.ReserveSpill(ctx, n)
	if err != nil {
		return err
	}
	h.releases = append(h.releases, rel)
	return nil
}

func (h *sedReplaySpillHold) ReserveFreeSpill(ctx context.Context, n int64) error {
	return h.ReserveSpill(ctx, n)
}

func (h *sedReplaySpillHold) Close() {
	for _, rel := range h.releases {
		rel()
	}
	h.releases = nil
}

func (q *sedReplaySpillQuota) ReserveSpill(_ context.Context, n int64) (func(), error) {
	if q.used+n > q.maximum {
		return nil, &toolcontract.ProgramMemoryLimitError{LimitID: "session_spill_bytes", Maximum: q.maximum, Observed: q.used + n}
	}
	q.used += n
	released := false
	return func() {
		if !released {
			released = true
			q.used -= n
		}
	}, nil
}

type sedReplayNoSub struct{}

func (sedReplayNoSub) Substitute(context.Context, commandprogram.ExpansionScope, commandprogram.SubstitutionRequest, io.Writer) (toolcontract.ProducerResult, error) {
	return toolcontract.ProducerResult{}, errors.New("contract fixtures run no substitutions")
}

type sedReplayHarness struct {
	t           *testing.T
	root        string
	tc          tools.ToolContext
	owners      *textutil.Owners
	memory      *toolcontract.ProgramMemory
	spills      *textutil.Spills
	quota       *sedReplaySpillQuota
	publication commandprogram.OutputPublication
	runs        int
}

type sedReplayRun struct {
	stdout, stderr string
	result         toolcontract.ProducerResult
	err            error
}

func newSedReplayHarness(t *testing.T) *sedReplayHarness {
	t.Helper()
	root := t.TempDir()
	pins := &sedReplayPinLog{}
	boundary := sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true,
		RejectSymlinkEscape: true,
	}, []sandbox.ToolProfile{
		{
			ID:    toolprofiles.DefaultToolProfileID,
			Tools: map[string]bool{"read": true, "write": true, "edit": true, "replace_lines": true, "grep": true, "find": true, "stat": true, "wc": true, "list_dir": true, "chmod": true, "delete": true, "survey_repo": true},
		},
	})
	owners, err := textutil.NewOwners(native.ExecutionRevisions{Boundary: boundary}, pins)
	testutil.FailErr(t, "textutil owners", err)
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "program memory", err)
	owners.Revisions.Memory = memory
	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:               []projectroot.RootRef{{ID: "r1", Label: "root", Path: root, IsPrimary: true}},
			ActiveRootID:        "r1",
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			RepoFileCount:       100,
			RepoFileCountKnown:  true,
		},
		Identity: tools.InvocationIdentity{
			Agent:     toolprofiles.DefaultToolProfileID,
			SessionID: "test-session",
		},
	}
	quota := &sedReplaySpillQuota{maximum: 1 << 30}
	mutations, err := mutation.NewOwners(native.ExecutionRevisions{Boundary: boundary, Memory: memory}, pins, mutation.Operations{
		Write:   &native.WriteTool{Boundary: boundary},
		Delete:  &native.DeleteTool{Boundary: boundary},
		Move:    &native.MoveTool{Boundary: boundary},
		Copy:    &native.CopyTool{Boundary: boundary},
		Mkdir:   &native.MkdirTool{Boundary: boundary},
		Chmod:   &native.ChmodTool{Boundary: boundary},
		Chown:   &native.ChownTool{Boundary: boundary},
		Times:   &native.TimesTool{Boundary: boundary},
		Extract: &native.ExtractArchiveTool{Boundary: boundary},
	})
	testutil.FailErr(t, "mutation owners", err)
	mutations.Admission = &sedReplaySpillQuota{maximum: 1 << 30}
	paths, err := projectpaths.NewProgramPaths(t.Context(), boundary, tc, "")
	testutil.FailErr(t, "program paths", err)
	publication := &mutation.Publication{
		Owners:  mutations,
		Program: mutation.Program{Paths: paths},
		Tools:   tc,
		Admission: tools.CommandOutputAdmission{Begin: func(context.Context, commandprogram.OutputDestination, tools.CommandOutputTarget) (tools.CommandOutputWrite, error) {
			return tools.CommandOutputWrite{
				Publish: func(ctx context.Context, apply func(context.Context, tools.ToolContext) (commandprogram.OutputPublished, error)) (commandprogram.OutputPublished, error) {
					return apply(ctx, tc)
				},
				Abandon: func(context.Context, error) error { return nil },
			}, nil
		}},
	}
	return &sedReplayHarness{
		t:           t,
		root:        root,
		tc:          tc,
		owners:      owners,
		memory:      memory,
		spills:      &textutil.Spills{},
		quota:       quota,
		publication: publication,
	}
}

func (h *sedReplayHarness) seed(name, content string) {
	h.t.Helper()
	path := filepath.Join(h.root, name)
	testutil.FailErr(h.t, "mkdir", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(h.t, "write "+name, os.WriteFile(path, []byte(content), 0o644))
}

func (h *sedReplayHarness) read(name string) string {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.root, name))
	testutil.FailErr(h.t, "read "+name, err)
	return string(data)
}

func (h *sedReplayHarness) run(source string) sedReplayRun {
	h.t.Helper()
	parsed, err := commandsurfacetest.Admit(h.t, []byte(source), commandsurface.ParseOptions{SourceName: "inline"})
	testutil.FailErr(h.t, "parse "+source, err)
	statement := parsed.View(h.t).Statements[0]
	command := statement.Command.(commandsurface.SimpleCommand)
	frame, err := commandprogram.NewVariables(h.t.Context(), h.memory, "inline", nil, nil)
	testutil.FailErr(h.t, "frame", err)
	defer frame.Close()
	expander, err := commandprogram.NewWordExpander(commandprogram.ExpanderPorts{
		Substitutions: sedReplayNoSub{},
		Files:         commandsurface.OSGlobFiles{Dir: h.root},
		Memory:        h.memory,
	})
	testutil.FailErr(h.t, "expander", err)
	var argv commandprogram.Fields
	for _, word := range command.Words {
		fields, err := expander.ExpandFields(h.t.Context(), frame, word)
		testutil.FailErr(h.t, "expand", err)
		argv = append(argv, fields...)
	}
	environment, unresolved, releaseEnvironment, err := frame.Environment(h.t.Context(), nil)
	testutil.FailErr(h.t, "environment", err)
	defer releaseEnvironment()
	h.runs++
	request := commandprogram.OperationRequest{
		Invocation: toolcontract.OperationInvocation{
			Kind: toolcontract.ProgramChildInvocation,
			Identity: toolcontract.ExecutionIdentity{
				ProgramID:   "program",
				NodeID:      string(statement.ID),
				ExecutionID: "child-" + strconv.Itoa(h.runs),
			},
			ActorID:       "actor",
			SessionID:     "session",
			Scope:         toolcontract.OperationScope{Kind: toolcontract.ProjectOperationScope, ProjectID: "project"},
			SourceUnitID:  "inline",
			Span:          statement.Span,
			CatalogDigest: toolcontract.LanguageCatalogDigest(),
		},
		OperationID:           argv[0].Value,
		Statement:             statement,
		Argv:                  argv,
		Environment:           environment,
		UnresolvedEnvironment: unresolved,
	}
	ports := textutil.Ports{
		ToolContext: h.tc,
		Memory:      h.memory,
		Spills:      h.spills,
		Admission:   h.quota,
		Publication: h.publication,
	}
	builtins := h.owners.Builtins(ports)
	var stdout, stderr bytes.Buffer
	result, err := builtins[argv[0].Value].Invoke(h.t.Context(), request, commandprogram.Streams{
		Input:  io.NopCloser(strings.NewReader("")),
		Output: &stdout,
		Error:  &stderr,
	})
	return sedReplayRun{
		stdout: stdout.String(),
		stderr: stderr.String(),
		result: result,
		err:    err,
	}
}
