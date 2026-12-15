package command

import (
	"bytes"
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

// Shared grammar initialization and query compilation can outlive a context.
// Admit at most eight concurrent misses (at most 1 MiB of owned source copies).
// Never queue optional navigation behind another command.
var commandReadParses = readParsePool{
	slots: make(chan struct{}, 8),
	parse: parseSourceNavUnits,
}

type readParsePool struct {
	slots chan struct{}
	parse func(context.Context, areaReadInput) (string, []string, *guidance.SourceNavParsedUnits)
}

type readParseResult struct {
	source    []byte
	lang      string
	callables []string
	units     *guidance.SourceNavParsedUnits
}

// Record the delivered span even if optional analysis cannot start. Leave
// SourceBytes absent on a miss so Prepare cannot retry an unbounded parse.
// Only this foreground owner may populate the observation and its cache.
func (pool readParsePool) record(ctx context.Context, nav *guidance.SourceNavObservation, in areaReadInput) (readParseResult, bool) {
	nav.Reads = append(nav.Reads, guidance.SourceNavReadWindow{
		RootID: in.rootID, ViewID: in.viewID, Path: in.fileRel, Revision: in.revision,
		FirstLine: in.firstLine, LastLine: in.lastLine,
	})
	parseCtx, cancel, admitted := optionalNavWorkContext(ctx, nav, 0, 0)
	if !admitted {
		return readParseResult{}, false
	}
	defer cancel()
	started := time.Now()
	if source, parsed, ok := nav.LookupReadCache(in.rootID, in.viewID, in.fileRel, in.revision); ok {
		in.captured, in.reusedParsed = source, parsed
	}
	result, completed := pool.capture(parseCtx, in)
	nav.CaptureWorkElapsed += time.Since(started)
	if !readParseActive(parseCtx) {
		nav.CaptureWorkElapsed = max(nav.CaptureWorkElapsed, sourcenav.DefaultForegroundBudget)
		return readParseResult{}, false
	}
	if completed && result.units != nil {
		w := &nav.Reads[len(nav.Reads)-1]
		w.SourceBytes, w.ParsedUnits = result.source, result.units
		if in.reusedParsed == nil {
			nav.StoreReadCache(in.rootID, in.viewID, in.fileRel, in.revision, result.source, result.units)
		}
	}
	return result, completed
}

func readParseActive(ctx context.Context) bool {
	deadline, timed := ctx.Deadline()
	return ctx.Err() == nil && (!timed || time.Now().Before(deadline))
}

func (pool readParsePool) capture(ctx context.Context, in areaReadInput) (readParseResult, bool) {
	if !readParseActive(ctx) {
		return readParseResult{}, false
	}
	if in.reusedParsed != nil {
		lang, names, units := parseSourceNavUnits(ctx, in)
		return readParseResult{in.captured, lang, names, units}, readParseActive(ctx)
	}
	select {
	case pool.slots <- struct{}{}:
	default:
		return readParseResult{}, false
	}

	// Clone before the caller can release the command's capture reservation.
	// Do not give the worker access to the live invocation or directory policy.
	input := areaReadInput{
		rootID: in.rootID, viewID: in.viewID, fileRel: in.fileRel, revision: in.revision,
		firstLine: in.firstLine, lastLine: in.lastLine, captured: bytes.Clone(in.captured),
	}
	ready := make(chan readParseResult, 1)
	go func() {
		defer func() {
			// A parser panic on this goroutine cannot unwind to command recovery.
			_ = recover()
			<-pool.slots
			close(ready)
		}()
		if !readParseActive(ctx) {
			return
		}
		lang, names, units := pool.parse(ctx, input)
		if readParseActive(ctx) {
			ready <- readParseResult{input.captured, lang, names, units}
		}
	}()
	select {
	case <-ctx.Done():
	case result, ok := <-ready:
		if ok && readParseActive(ctx) {
			return result, true
		}
	}
	return readParseResult{}, false
}
