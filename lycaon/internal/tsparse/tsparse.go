// Package tsparse bounds source parsing and preserves failure diagnostics.
package tsparse

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/odvcencio/gotreesitter"
)

// Parses counts tree-sitter parse invocations by operation label and grammar.
// Its cardinality is bounded by the closed production operation-label set
// times the registered grammars.
var Parses = workcount.For("tree_sitter_parses")

// ParseKey is the Parses key for parses of lang under operation.
func ParseKey(operation string, lang *gotreesitter.Language) string {
	return operation + "." + lang.Name
}

// Parse returns a complete tree, including syntax faults, or a Failure. It
// counts in the budget of ctx, or in one of its own.
func Parse(ctx context.Context, lang *gotreesitter.Language, src []byte, purpose Purpose) (*gotreesitter.Tree, error) {
	within, stop, err := WithBudget(ctx, lang, purpose)
	if err != nil {
		return nil, newFailure(lang, src, "configuration", 0, errors.Unwrap(err))
	}
	defer stop()
	return ParseWithin(within, lang, src, budgetOf(within).limit)
}

// ParseWithin accepts an explicit positive timeout for bounded diagnostics.
func ParseWithin(ctx context.Context, lang *gotreesitter.Language, src []byte, timeout time.Duration) (tree *gotreesitter.Tree, err error) {
	start := time.Now()
	failure := newFailure(lang, src, "", timeout, nil)
	defer func() {
		if recovered := recover(); recovered != nil {
			failure.Reason = ReasonPanic
			failure.Cause = fmt.Errorf("parser panic: %v", recovered)
			err = failure
		}
		if failure.Cause != nil {
			failure.Detail = failure.Cause.Error()
		}
		failure.ElapsedMS = time.Since(start).Milliseconds()
		if err != nil && tree != nil {
			tree.Release()
			tree = nil
		}
	}()
	if timeout <= 0 {
		failure.Reason = "configuration"
		failure.Cause = fmt.Errorf("source parsing timeout must be positive")
		return nil, failure
	}
	if lang == nil {
		failure.Reason = "unavailable"
		failure.Cause = fmt.Errorf("source grammar is unavailable")
		return nil, failure
	}
	if ctx.Err() != nil {
		failure.Reason, failure.Cause = contextStop(ctx)
		return nil, failure
	}
	p := gotreesitter.NewParser(lang)
	loadTables(lang)
	p.SetTimeoutMicros(uint64(max(1, timeout.Microseconds())))
	var canceled uint32
	p.SetCancellationFlag(&canceled)
	stop := context.AfterFunc(ctx, func() { atomic.StoreUint32(&canceled, 1) })
	defer stop()
	Parses.Inc(ParseKey(workcount.OperationOf(ctx), lang))
	tree, err = p.Parse(src)
	if err != nil {
		failure.Reason, failure.Cause = ReasonParserError, err
		var stopped *gotreesitter.ParseStoppedEarlyError
		if errors.As(err, &stopped) {
			failure.Reason = string(stopped.Reason)
			failure.captureRuntime(stopped.Runtime)
		}
		if ctx.Err() != nil {
			failure.Reason, failure.Cause = contextStop(ctx)
		}
		return tree, failure
	}
	if tree == nil {
		failure.Reason = "no_tree"
		return nil, failure
	}
	runtime := tree.ParseRuntime()
	failure.ParsedBytes = int(runtime.LastTokenEndByte)
	if ctx.Err() != nil {
		failure.Reason, failure.Cause = contextStop(ctx)
		return tree, failure
	}
	if tree.ParseStoppedEarly() {
		failure.Reason = string(tree.ParseStopReason())
		failure.captureRuntime(runtime)
		return tree, failure
	}
	return tree, nil
}
