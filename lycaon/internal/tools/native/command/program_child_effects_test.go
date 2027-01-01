package command

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A dispatcher's preflight reviews what its child will do: two-word children
// resolve like dispatch, nested dispatchers contribute their own child, and a
// child it cannot classify counts as every effect, never as a read.
func TestDispatcherPreflightClassifiesItsChild(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "catalog", err)
	c := &childEffects{binder: commandprogram.CatalogBinder{}, commands: commandIndex(catalog)}
	effects := func(source string) toolcontract.CommandEffects {
		var argv commandprogram.Fields
		for _, word := range strings.Fields(source) {
			argv = append(argv, commandprogram.Field{Value: word})
		}
		return c.boundChild(t.Context(), c.commands[argv[0].Value], commandprogram.OperationRequest{Argv: argv})
	}
	has := func(set toolcontract.CommandEffects, class toolcontract.CommandEffectClass) bool {
		for _, c := range set.Classes() {
			if c == class {
				return true
			}
		}
		return false
	}
	if got := effects("env FOO=1 git push origin main"); !has(got, toolcontract.CommandNetworkEgress) {
		t.Errorf("env git push = %v, want network egress", got.Classes())
	}
	if got := effects("env FOO=1 xargs rm"); !has(got, toolcontract.CommandMutation) {
		t.Errorf("env xargs rm = %v, want mutation", got.Classes())
	}
	if got := effects("xargs grep needle"); has(got, toolcontract.CommandMutation) || has(got, toolcontract.CommandNetworkEgress) {
		t.Errorf("xargs grep = %v, want a read", got.Classes())
	}
	if got := effects("find . -exec sed -i s/a/b/ {} ;"); !has(got, toolcontract.CommandMutation) {
		t.Errorf("find -exec sed -i = %v, want mutation", got.Classes())
	}
	if got := effects("find . -exec no-such-command {} ;"); !has(got, toolcontract.CommandMutation) || !has(got, toolcontract.CommandNetworkEgress) {
		t.Errorf("unclassified child = %v, want every effect", got.Classes())
	}
	if got := effects("find . -exec rm {} ; -exec echo {} ;"); !has(got, toolcontract.CommandMutation) {
		t.Errorf("find -exec rm -exec echo = %v, want the effects of both", got.Classes())
	}
	if got := effects("env FOO=1 git -C sub push origin main"); !has(got, toolcontract.CommandNetworkEgress) {
		t.Errorf("env git -C push = %v, want network egress", got.Classes())
	}
	if got := effects("env FOO=1 git -C sub frobnicate"); !has(got, toolcontract.CommandMutation) || !has(got, toolcontract.CommandNetworkEgress) {
		t.Errorf("env git with an unknown subcommand = %v, want every effect", got.Classes())
	}
	// Without an owner that can name the mode, every mode counts.
	if got := effects("xargs sort"); !has(got, toolcontract.CommandMutation) {
		t.Errorf("xargs sort without a selector = %v, want its write mode counted", got.Classes())
	}
}

// A child whose owner names its mode from argv contributes that mode alone,
// and a selector that cannot say keeps the union.
func TestDispatcherPreflightUsesTheChildsSelectedMode(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "catalog", err)
	var asked []string
	selector := func(_ context.Context, argv commandprogram.Fields) (string, bool) {
		asked = append(asked, strings.Join(argv.Values(), " "))
		switch {
		case argv[0].Value == "sort" && len(argv) > 1 && argv[1].Value == "-o":
			return "-o", true
		case argv[0].Value == "sort":
			return "always", true
		}
		return "", false
	}
	c := &childEffects{binder: commandprogram.CatalogBinder{}, commands: commandIndex(catalog),
		natives: map[string]NativeOperation{"sort": {SelectMode: selector}, "yq": {SelectMode: selector}}}
	effects := func(source string) toolcontract.CommandEffects {
		var argv commandprogram.Fields
		for _, word := range strings.Fields(source) {
			argv = append(argv, commandprogram.Field{Value: word})
		}
		return c.boundChild(t.Context(), c.commands[argv[0].Value], commandprogram.OperationRequest{Argv: argv})
	}
	mutates := func(set toolcontract.CommandEffects) bool {
		return slices.Contains(set.Classes(), toolcontract.CommandMutation)
	}
	if got := effects("env LC_ALL=C sort file"); mutates(got) {
		t.Errorf("env sort = %v, want a read", got.Classes())
	}
	if got := effects("xargs sort -o out"); !mutates(got) {
		t.Errorf("xargs sort -o = %v, want its write", got.Classes())
	}
	if got := effects("find . -exec yq .a {} +"); !mutates(got) {
		t.Errorf("a selector that cannot say = %v, want the union", got.Classes())
	}
	if !slices.Contains(asked, "sort file") || !slices.Contains(asked, "yq .a {}") {
		t.Errorf("selectors asked %q", asked)
	}
}

type reopeningStreams struct{ opened *int }

func (reopeningStreams) RequiredEffects() toolcontract.CommandEffects { return 0 }
func (reopeningStreams) CheckOutputAdmission(context.Context) error   { return nil }
func (reopeningStreams) InputFiles(commandsurface.NodeID) []string    { return nil }
func (s reopeningStreams) PrepareStreams(context.Context) (commandprogram.Streams, error) {
	*s.opened++
	return commandprogram.Streams{}, nil
}

// A nested child is its own execution under the parent's scope and process
// controls. Its effect mode and gap are its own facts, it never reopens the
// parent's redirections, and a lost reserved folder stays attached to every
// variable the child inherits with the parent's value.
func TestNestedRequestDerivesItsOwnAuthority(t *testing.T) {
	opened := 0
	parent := commandprogram.OperationRequest{
		Wait: &commandprogram.ExecutionWait{},
		Invocation: toolcontract.OperationInvocation{
			Identity: toolcontract.ExecutionIdentity{ProgramID: "program", NodeID: "node", ExecutionID: "parent"},
			Scope:    toolcontract.OperationScope{Kind: toolcontract.ProjectOperationScope, ProjectID: "project"},
		},
		OperationID:           "env",
		Argv:                  commandprogram.Fields{{Value: "env"}, {Value: "rm"}, {Value: "x"}},
		Environment:           []string{"KEPT=@db/a", "OVERRIDDEN=@db/b", "REMOVED=@db/c", "PLAIN=ok"},
		UnresolvedEnvironment: []string{"KEPT", "OVERRIDDEN", "REMOVED"},
		EffectMode:            "read",
		Gap:                   &toolcontract.NativeGap{Command: "env", Code: "COMMAND_OPTION_UNSUPPORTED"},
		StreamPreparation:     reopeningStreams{opened: &opened},
		Process:               commandprogram.ChildProcess{IgnoreHangup: true},
	}
	argv := commandprogram.Fields{{Value: "rm"}, {Value: "x"}}
	child := nestedRequest(parent, argv, map[string]string{"KEPT": "@db/a", "OVERRIDDEN": "./local", "PLAIN": "ok", "ADDED": "@db/a"})

	if child.Invocation.Identity.ParentExecutionID != "parent" || child.Invocation.Identity.ExecutionID == "parent" || child.Invocation.Scope != parent.Invocation.Scope {
		t.Fatalf("child identity = %+v scope %+v, want a new execution under the parent's scope", child.Invocation.Identity, child.Invocation.Scope)
	}
	if child.Wait != parent.Wait || !child.Process.IgnoreHangup || child.OperationID != "rm" || len(child.Argv) != 2 {
		t.Fatalf("child = %+v, want the parent's wait and process controls on its own argv", child)
	}
	if want := []string{"ADDED=@db/a", "KEPT=@db/a", "OVERRIDDEN=./local", "PLAIN=ok"}; !slices.Equal(child.Environment, want) {
		t.Fatalf("child environment = %q, want %q", child.Environment, want)
	}
	if want := []string{"KEPT"}; !slices.Equal(child.UnresolvedEnvironment, want) {
		t.Fatalf("child unresolved environment = %q, want %q", child.UnresolvedEnvironment, want)
	}
	if child.EffectMode != "" || child.Gap != nil {
		t.Fatalf("child effect mode %q gap %+v, want neither inherited from the parent", child.EffectMode, child.Gap)
	}
	if err := child.CheckOutputAdmission(t.Context()); err != nil || child.StreamPreparation != nil || opened != 0 {
		t.Fatalf("child stream preparation %v opened %d err %v, want the parent's prepared streams only", child.StreamPreparation, opened, err)
	}
}

type nestedCommandMode interface {
	EffectMode(context.Context, commandprogram.OperationRequest) string
}

type observedNestedCommand struct {
	nestedCommandMode
	jobBuiltin
}

// DuringNestedWrite observes the destination before the first nested dispatch.
// The caller can check state access without risking recursive lock acquisition.
func DuringNestedWrite(env commandprogram.OperationDispatcher, check func(*ProgramDispatcher, context.Context, commandprogram.OperationRequest)) commandprogram.OperationDispatcher {
	invoke := func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		probe := func() { check(request.Nested.(*ProgramDispatcher), ctx, request) }
		streams.Output = nestedDestination{streams.Output, probe}
		streams.Error = nestedDestination{streams.Error, probe}
		return env.Invoke(ctx, request, streams)
	}
	return observedNestedCommand{env.(nestedCommandMode), invoke}
}

type nestedDestination struct {
	io.Writer
	probe func()
}

func (w nestedDestination) Write(p []byte) (int, error) {
	w.probe()
	return w.Writer.Write(p)
}

// DispatchAvailable checks that a synchronous write leaves the dispatcher free.
func (d *ProgramDispatcher) DispatchAvailable() bool {
	if !d.shared.mu.TryLock() {
		return false
	}
	d.shared.mu.Unlock()
	return true
}

// RecordSiblingRefusal exercises child preparation, refusal and settlement.
func (d *ProgramDispatcher) RecordSiblingRefusal(ctx context.Context, parent commandprogram.OperationRequest) bool {
	spec := d.run.commands["date"]
	argv := valueFields([]string{"date", "--unknown-option"})
	request := nestedRequest(parent, argv, environmentMap(parent.Environment))
	_, cause := d.binder.Bind(spec, argv)
	if cause == nil {
		return false
	}
	result, err := d.refuseArgv(ctx, spec, request, cause, commandprogram.Streams{Error: io.Discard})
	record := d.firstRejection()
	return err != nil && result.Terminal == toolcontract.ProducerRefused && record != nil && record.operation.Command() == "date"
}
