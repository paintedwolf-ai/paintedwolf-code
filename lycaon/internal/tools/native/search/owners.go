// Package search implements native search and discovery through held roots,
// shared directory observations, execution revisions, and textsearch.
package search

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// PinRecorder retains the revisions one execution captured
// (invocation.SQLRecorder.RecordRevisionPins). pins hold ordinals first,
// first+1, ... in capture order.
type PinRecorder interface {
	RecordRevisionPins(ctx context.Context, executionID string, first int, pins []toolcontract.ExecutionRevision) error
}

// Remover is the recoverable removal owner find -delete routes through. It
// journals one entry so the removal can be restored, refuses a non-empty
// directory, and never follows a final link.
type Remover interface {
	RemoveRecoverable(ctx context.Context, tc tools.ToolContext, target projectpaths.BoundPath) error
}

// DeleteRemover is the production Remover: the shared delete operation rm and
// rmdir also call, removing one entry (a file, link or empty directory)
// through its recoverable source journal.
type DeleteRemover struct{ Delete *native.DeleteTool }

func (d DeleteRemover) RemoveRecoverable(ctx context.Context, tc tools.ToolContext, target projectpaths.BoundPath) error {
	_, err := d.Delete.Delete(ctx, native.DeleteInput{Paths: []string{target.Resolved.Abs}}, tc)
	return err
}

// PlanMode selects whether eligible rg --files and find invocations use the
// catalog candidate path. Production uses PlanModeAuto; tests may force on or
// off to assert byte-for-byte parity.
type PlanMode uint8

const (
	PlanModeAuto PlanMode = iota
	PlanModeForceOn
	PlanModeForceOff
)

// Owners holds the shared operations behind every search utility. One value
// serves many programs; per-invocation state lives in Prepared.
type Owners struct {
	// Admission is the invoking program's existing session spill quota.
	Admission tooloutput.SpillAdmission
	// Spills provides managed private sort runs for spill-backed readtags sorting.
	Spills    textutil.SpillStorage
	Revisions native.ExecutionRevisions
	Pins      PinRecorder
	// Remover is required for find -delete; without it -delete refuses
	// before the walk starts.
	Remover Remover
	// ReadBytes bounds one captured input; zero selects the read door budget.
	ReadBytes int64
	// StreamBytes bounds one invocation's stdout; zero selects stream_bytes.
	StreamBytes int64
	// Now is find's reference time for -mtime; nil reads the clock once per
	// invocation.
	Now func() time.Time
	// Catalog shares validated directory membership and content filters.
	// Nil uses live traversal and content reads.
	Catalog *sourcecatalog.Catalog
	// PlanMode controls indexed candidate planning for rg --files and find.
	PlanMode PlanMode
	// OnPipelinePlan observes which typed or generic pipeline plan ran.
	OnPipelinePlan func(commandprogram.TypedPipePlan)
	// FzfTerminal and FzfEffect are typed ports for interactive and
	// effect-capable fzf execution (IS09).
	FzfTerminal FzfTerminalPort
	FzfEffect   FzfEffectPort

	// overrides replaces catalog limits in fixtures that cannot reach them.
	overrides map[string]int64
	// indexedPageSize overrides PathCandidateQuery.PageSize in tests.
	indexedPageSize int
	// onIndexedPage is a test hook invoked after each non-empty NextPage call.
	onIndexedPage func(pageNum int)

	catalog toolcontract.LanguageCatalog
	specs   map[string]toolcontract.CommandSpecification
	ops     map[string]string
	regex   textsearch.Limits
}

type utility func(*invocation) error

var utilities = map[string]utility{"grep": runGrep, "rg": runRg, "find": runFind, "tree": runTree, "fzf": runFzf, "readtags": runReadtags}

// NewOwners binds the frozen catalog's specifications and operation identities.
func NewOwners(revisions native.ExecutionRevisions, pins PinRecorder, remover Remover) (*Owners, error) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return nil, err
	}
	regex, err := textsearch.CatalogLimits()
	if err != nil {
		return nil, err
	}
	o := &Owners{Revisions: revisions, Pins: pins, Remover: remover, catalog: catalog, specs: map[string]toolcontract.CommandSpecification{}, ops: map[string]string{}, regex: regex}
	for _, command := range catalog.Commands {
		if _, ok := utilities[command.Name]; ok {
			o.specs[command.Name] = command
		}
	}
	for _, disposition := range catalog.Tools {
		for _, form := range disposition.CommandForms {
			if _, ok := o.specs[form]; ok {
				o.ops[form] = disposition.Tool
			}
		}
	}
	for name := range utilities {
		if _, ok := o.specs[name]; !ok {
			return nil, fmt.Errorf("search utility %s is not in the language catalog", name)
		}
		if o.ops[name] == "" {
			if name == "fzf" {
				o.ops[name] = name
			} else {
				return nil, fmt.Errorf("search utility %s has no catalog operation identity", name)
			}
		}
	}
	return o, nil
}

// Operation returns the catalog operation identity that owns a command or
// one of its aliases.
func (o *Owners) Operation(command string) (string, bool) {
	spec, ok := o.spec(command)
	if !ok {
		return "", false
	}
	return o.ops[spec.Name], true
}

// Commands lists every catalog command these owners serve.
func (o *Owners) Commands() []string {
	out := make([]string, 0, len(o.specs))
	for _, command := range o.catalog.Commands {
		if _, ok := o.specs[command.Name]; ok {
			out = append(out, command.Name)
		}
	}
	return out
}

func (o *Owners) spec(word string) (toolcontract.CommandSpecification, bool) {
	if spec, ok := o.specs[word]; ok {
		return spec, true
	}
	for _, spec := range o.specs {
		for _, alias := range spec.Aliases {
			if alias == word {
				return spec, true
			}
		}
	}
	return toolcontract.CommandSpecification{}, false
}

// SelectMode names the effect mode argv selects, as Prepare's binding does.
func (o *Owners) SelectMode(argv commandprogram.Fields) (string, bool) {
	if len(argv) == 0 {
		return "", false
	}
	spec, ok := o.spec(argv[0].Value)
	if !ok {
		return "", false
	}
	bound, err := bindSearchArgv(spec, argv)
	if err != nil {
		return "", false
	}
	if bound.Command == "fzf" {
		return commandmode.FzfModeFromBound(bound)
	}
	return EffectMode(bound), true
}

// EffectMode names the catalog effect mode a bound form selects.
// Unresolved fzf invocations conservatively select effect mode rather than
// falling back to read-only.
func EffectMode(argv commandprogram.BoundArgv) string {
	switch argv.Command {
	case "find":
		mode, _ := commandmode.FindMode(argv)
		return mode
	case "fzf":
		if mode, ok := commandmode.FzfModeFromBound(argv); ok {
			return mode
		}
		return string(FzfModeEffect)
	default:
		return "always"
	}
}

// Prepared is one bound utility invocation. InvokeOwner matches
// toolexecution.PreparedNativeEffect: streams reach it only after admission.
type Prepared struct {
	Operation string
	Mode      string
	Argv      commandprogram.BoundArgv
	Review    commandprogram.ArgvReview
	owners    *Owners
	paths     *projectpaths.ProgramPaths
	dispatch  commandprogram.Dispatch
	request   commandprogram.OperationRequest
	spec      toolcontract.CommandSpecification
	run       utility
	bindErr   *commandprogram.ArgvError
	fzfPlan   *fzfPreparedPlan
}

// Prepare binds a reached command through the catalog option grammar.
func (o *Owners) Prepare(paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (Prepared, error) {
	return o.PrepareContext(context.Background(), paths, dispatch, request)
}

// PrepareContext binds a reached command through the catalog option grammar
// using ctx for any option-file revision capture required to freeze the plan.
func (o *Owners) PrepareContext(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (Prepared, error) {
	if err := request.Validate(); err != nil {
		return Prepared{}, err
	}
	spec, ok := o.spec(request.Argv[0].Value)
	if !ok || paths == nil {
		return Prepared{}, fmt.Errorf("%s is not a search command", request.Argv[0].Value)
	}
	if request.OperationID != spec.Name {
		return Prepared{}, fmt.Errorf("request names operation %s, not command %s", request.OperationID, spec.Name)
	}
	bound, err := bindSearchArgv(spec, request.Argv)
	var bindErr *commandprogram.ArgvError
	if err != nil {
		if !errors.As(err, &bindErr) || bindErr.Code != "COMMAND_OPERAND_INVALID" {
			return Prepared{}, argvRejection(err, spec)
		}
	}
	review := bound.Review(o.ops[spec.Name])
	review.PathTargets = searchPathTargets(bound)
	mode := EffectMode(bound)
	var fzfPlan *fzfPreparedPlan
	if spec.Name == "fzf" && bindErr == nil {
		plan, planMode, planErr := o.prepareFzf(ctx, paths, request, &review)
		if planErr != nil {
			var argvErr *commandprogram.ArgvError
			if errors.As(planErr, &argvErr) && argvErr.Code == "COMMAND_OPERAND_INVALID" {
				bindErr = argvErr
			} else {
				return Prepared{}, planErr
			}
		} else {
			fzfPlan = plan
			mode = planMode
		}
	}
	return Prepared{Operation: o.ops[spec.Name], Mode: mode, Argv: bound, Review: review, owners: o, paths: paths, dispatch: dispatch, request: request, spec: spec, run: utilities[spec.Name], bindErr: bindErr, fzfPlan: fzfPlan}, nil
}

// searchPathTargets mirrors each owner's typed operand grammar. Patterns,
// expressions and find primaries are data, not filesystem authority.
func searchPathTargets(bound commandprogram.BoundArgv) []commandprogram.PathTarget {
	targets := []commandprogram.PathTarget{}
	add := func(path string, write bool) {
		if path != "" && path != "-" {
			targets = append(targets, commandprogram.PathTarget{Path: path, Write: write})
		}
	}
	for _, item := range bound.Items {
		if item.Option != nil && item.Option.ValueRole == "path" {
			for _, value := range item.Option.Values {
				add(value.Value, false)
			}
		}
	}
	if bound.Command == "fzf" || bound.Command == "readtags" {
		return targets
	}
	if bound.Command == "find" {
		_, deletes := bound.Last("-delete")
		items := bound.Items
		for len(items) > 0 && items[0].Option != nil {
			items = items[1:]
		}
		for len(items) > 0 && items[0].Operand != nil && !expressionWord(items[0].Operand.Value) {
			add(items[0].Operand.Value, deletes)
			items = items[1:]
		}
		return targets
	}
	operands := bound.Operands().Values()
	if bound.Command == "rg" {
		if _, files := bound.Last("--files"); files {
			for _, path := range operands {
				add(path, false)
			}
			return targets
		}
	}
	explicit := false
	for _, item := range bound.Items {
		if item.Option != nil && (item.Option.Key == "-e" || item.Option.Key == "-f") {
			explicit = true
		}
	}
	if !explicit && len(operands) > 0 {
		operands = operands[1:]
	}
	for _, path := range operands {
		add(path, false)
	}
	return targets
}

func bindSearchArgv(spec toolcontract.CommandSpecification, argv commandprogram.Fields) (commandprogram.BoundArgv, error) {
	return commandmode.BindSearchArgv(spec, argv)
}

// InvokeOwner runs the bound utility once and settles its producer outcome.
func (p Prepared) InvokeOwner(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	if p.run == nil {
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, fmt.Errorf("search invocation is not prepared")
	}
	if p.Argv.Help && p.spec.Name != "rg" && p.spec.Name != "fzf" && p.spec.Name != "readtags" {
		if streams.Input != nil {
			_ = streams.Input.Close()
		}
		return commandprogram.WriteCatalogHelp(p.spec, streams.Output)
	}
	inv := newInvocation(ctx, p, tc, streams)
	defer inv.closePins()
	defer func() {
		for _, release := range inv.releases {
			release()
		}
	}()
	if p.spec.Name == "find" || p.spec.Name == "readtags" {
		inv.failure = 1
	}
	var err error
	if p.bindErr != nil {
		err = inv.usage(p.bindErr.Word, p.bindErr.Expected)
	} else {
		err = p.run(inv)
	}
	if err == nil {
		err = ctx.Err()
	}
	if drained := inv.out.drain(); err == nil {
		err = drained
	}
	if err == nil {
		err = inv.out.flush()
	}
	if streams.Input != nil {
		_ = streams.Input.Close()
	}
	return inv.settle(err)
}

func (o *Owners) readBytes() int64 {
	if o.ReadBytes > 0 {
		return o.ReadBytes
	}
	return o.limit("whole_file_bytes")
}

func (o *Owners) streamBytes() int64 {
	if o.StreamBytes > 0 {
		return o.StreamBytes
	}
	return o.limit("stream_throughput_bytes")
}

func (o *Owners) limit(id string) int64 {
	if value, ok := o.overrides[id]; ok {
		return value
	}
	for _, limit := range o.catalog.Language.Limits {
		if limit.ID == id {
			return limit.Maximum
		}
	}
	return 0
}

// argvRejection maps a binder error to its catalog rejection.
func argvRejection(err error, spec toolcontract.CommandSpecification) error {
	var argvErr *commandprogram.ArgvError
	if !errors.As(err, &argvErr) {
		return err
	}
	return errors.Join(err, &toolrejection.ToolReject{Code: argvErr.Code, Data: map[string]any{
		"command": spec.Name, "word": argvErr.Word, "expected": argvErr.Expected, "expected_form": spec.Argv,
		"source_start_byte": argvErr.Span.StartByte, "source_end_byte": argvErr.Span.EndByte, "source_line": argvErr.Span.Line, "source_column": argvErr.Span.Column,
	}})
}
