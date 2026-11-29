package secretcap

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/ptyinput"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// HasBoundValues reports whether this invocation resolved any capability.
func (r *Resolution) HasBoundValues() bool { return r != nil && len(r.values) > 0 }

// HoldLaunchSettlement lets later stages of an asynchronous command finish their own accounting.
func (r *Resolution) HoldLaunchSettlement(ctx context.Context) func() {
	if !r.HasBoundValues() {
		return func() {}
	}
	r.mu.Lock()
	r.pendingLaunches++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.pendingLaunches--
		finish := r.finishRequested && r.pendingLaunches == 0
		r.mu.Unlock()
		if finish {
			r.Finish(ctx)
		}
	}
}

// PrepareProcessFields binds a single stage to the references in its canonical inputs.
func (r *Resolution) PrepareProcessFields(ctx context.Context, fields []string) (*PreparedDelivery, error) {
	if r == nil {
		return nil, nil
	}
	ids := map[string]bool{}
	for _, field := range fields {
		for _, m := range secretmatch.ReferenceTokenIndexes(field) {
			id := field[m[2]:m[3]]
			if _, ok := r.values[id]; ok {
				ids[id] = true
			}
		}
	}
	return r.prepareIDs(ctx, ids, true, true)
}

// PrepareLocalDelivery limits the acknowledgement to the reviewed local process.
func (r *Resolution) PrepareLocalDelivery(ctx context.Context) (*PreparedDelivery, error) {
	if r == nil {
		return nil, nil
	}
	return r.prepareIDs(ctx, r.selectedIDs(nil), true, true)
}

type terminalSpan struct {
	id         string
	start, end int
}

// TerminalDelivery binds the rendered PTY input to private capability offsets.
type TerminalDelivery struct {
	payload    []byte
	resolution *Resolution
	first      map[string]int
}

// Format prevents diagnostic formatting from exposing the pending PTY input.
func (d TerminalDelivery) Format(state fmt.State, _ rune) {
	_, _ = state.Write([]byte("<terminal input>"))
}

// Bytes returns the rendered bytes for the single PTY write.
func (d TerminalDelivery) Bytes() []byte { return d.payload }

func (r *Resolution) RenderTerminalInput(input string) (TerminalDelivery, error) {
	if r == nil || len(r.terminalSpans) == 0 {
		payload, err := ptyinput.ExpandControlInput(input)
		return TerminalDelivery{payload: payload, resolution: r}, err
	}
	if r.Arguments["input"] != input {
		return TerminalDelivery{}, errors.New("terminal input changed after resolution")
	}
	first := map[string]int{}
	next := 0
	var crossed bool
	payload, err := ptyinput.ExpandObserved(input, func(start, end, output int) {
		for next < len(r.terminalSpans) && r.terminalSpans[next].end <= start {
			next++
		}
		if next == len(r.terminalSpans) {
			return
		}
		span := r.terminalSpans[next]
		if end <= span.start {
			return
		}
		if start < span.start || end > span.end {
			crossed = true
			return
		}
		if _, present := first[span.id]; !present {
			first[span.id] = output
		}
	})
	if err != nil {
		return TerminalDelivery{}, errors.New("invalid terminal control in protected input")
	}
	if crossed {
		return TerminalDelivery{}, errors.New("terminal control crosses a protected input boundary")
	}
	return TerminalDelivery{payload: payload, resolution: r, first: first}, nil
}

// Prepare checks current authority and returns a receipt bound to the accepted byte count.
func (d TerminalDelivery) Prepare(ctx context.Context) (func(int), error) {
	prepared, err := d.resolution.PrepareLocalDelivery(ctx)
	if err != nil {
		return nil, err
	}
	if prepared == nil {
		return func(int) {}, nil
	}
	return func(n int) {
		for id := range prepared.ids {
			offset, ok := d.first[id]
			if !ok || offset >= n {
				delete(prepared.ids, id)
			}
		}
		if len(prepared.ids) > 0 {
			prepared.Commit(ctx)
		}
	}, nil
}
