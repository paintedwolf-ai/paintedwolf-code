package textutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/errornode"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func (plan xargsPlan) replaced(inv *invocation, command commandprogram.Fields, lines [][]string) ([]commandprogram.Fields, error) {
	placeholder := plan.placeholder.Value
	argumentLimit, argvLimit := inv.limit("argument_bytes"), plan.maxChars
	if argvLimit <= 0 {
		argvLimit = inv.limit("argv_bytes")
	}
	var out []commandprogram.Fields
	for _, line := range lines {
		item := line[0]
		argv := commandprogram.Fields{command[0]}
		size := int64(len(command[0].Value))
		for _, word := range command[1:] {
			value := strings.ReplaceAll(word.Value, placeholder, item)
			if int64(len(value)) > argumentLimit {
				return nil, tools.CommandLimitExceeded("argument_bytes", argumentLimit, int64(len(value)))
			}
			size += int64(len(value))
			argv = append(argv, commandprogram.Field{Value: value, Span: word.Span})
		}
		if size > argvLimit {
			return nil, tools.CommandLimitExceeded("argv_bytes", argvLimit, size)
		}
		out = append(out, argv)
	}
	return out, nil
}

// batchRun is one launched batch and its captured streams.
type batchRun struct {
	argv     commandprogram.Fields
	out, err *meteredBuffer
	traceErr error
	outcome  batchOutcome
	done     chan struct{}
}

type batchOutcome struct {
	status  int
	stopped *toolcontract.ProducerResult
	failure error
}

var errBatchDeliveryStopped = errors.New("batch output delivery stopped")

// Closing the output cancels outstanding batches. Only the interruption
// caused by that cleanup belongs to the delivery error already retained.
func completedBatch(ctx context.Context, result toolcontract.ProducerResult, err error) batchOutcome {
	// The cancellation can meet a child at any step, before or after its owner
	// starts, so its stop code and wrapping differ; its receipt keeps them.
	if errornode.Same(context.Cause(ctx), errBatchDeliveryStopped) && onlyCanceled(err) &&
		result.Terminal == toolcontract.ProducerInterrupted && (result.StopCode.IsZero() || result.StopCode == policycode.ToolOwnerInterrupted) {
		return batchOutcome{}
	}
	return batchResult(result, err)
}

// onlyCanceled reports whether every failure in err is the cancellation. One
// joined with another failure still needs its own handling.
func onlyCanceled(err error) bool {
	if errornode.Same(err, context.Canceled) || errornode.Same(err, errBatchDeliveryStopped) {
		return true
	}
	switch node := err.(type) { //nolint:errorlint // Each node is judged by itself.
	case interface{ Unwrap() []error }:
		failures := node.Unwrap()
		for _, failure := range failures {
			if !onlyCanceled(failure) {
				return false
			}
		}
		return len(failures) > 0
	case interface{ Unwrap() error }:
		return onlyCanceled(node.Unwrap())
	}
	return false
}

func batchResult(result toolcontract.ProducerResult, failure error) batchOutcome {
	if failure != nil || result.Terminal != toolcontract.ProducerCompleted || !result.StopCode.IsZero() {
		return batchOutcome{stopped: &result, failure: failure}
	}
	switch result.Status {
	case 0, 126, 127:
		return batchOutcome{status: result.Status}
	case 255:
		return batchOutcome{status: 124}
	default:
		return batchOutcome{status: 123}
	}
}

func (b batchOutcome) stopsAdmission() bool {
	return b.stopped != nil || b.status > 123
}

func (b batchOutcome) hostStop() bool {
	return b.stopped != nil && !b.stopped.StopCode.IsZero()
}

// Keep the first early exit in input order unless a child reports a host stop.
func (b *batchOutcome) include(next batchOutcome) {
	if b.stopped != nil {
		if !b.hostStop() && next.hostStop() {
			*b = next
		}
		return
	}
	if next.stopped != nil || (!b.stopsAdmission() && next.status > b.status) {
		*b = next
	}
}

func (x xargsRun) deliver(run *batchRun) error {
	_, outErr := x.inv.out.Write(run.out.Bytes())
	_, err := x.inv.streams.Error.Write(run.err.Bytes())
	return batchFailure(outErr, err)
}

// Only a direct pipe error identifies the consumer that closed it.
func batchFailure(first, second error) error {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return errors.Join(first, second)
}

// trace writes the batch command line to stderr under -t.
func (x xargsRun) trace(w io.Writer, argv commandprogram.Fields) error {
	if !x.inv.flag("-t") {
		return nil
	}
	_, err := io.WriteString(w, strings.Join(argv.Values(), " ")+"\n")
	return err
}

func (x xargsRun) environment() map[string]string {
	environment := make(map[string]string, len(x.inv.request.Environment))
	for _, entry := range x.inv.request.Environment {
		name, value, _ := strings.Cut(entry, "=")
		environment[name] = value
	}
	return environment
}

// meteredBuffer captures one parallel batch stream under stream_bytes,
// charging program memory as it grows.
type meteredBuffer struct {
	ctx      context.Context
	memory   *toolcontract.ProgramMemory
	maximum  int64
	buffer   bytes.Buffer
	reserved int64
	releases []func()
}

func newMeteredBuffer(inv *invocation) *meteredBuffer {
	return &meteredBuffer{ctx: inv.ctx, memory: inv.ports.Memory, maximum: inv.limit("stream_bytes")}
}

func (b *meteredBuffer) Write(p []byte) (int, error) {
	size := int64(b.buffer.Len() + len(p))
	if size > b.maximum {
		return 0, tools.CommandLimitExceeded("stream_bytes", b.maximum, size)
	}
	if size > b.reserved {
		grow := max(size-b.reserved, 32<<10)
		release, err := b.memory.Reserve(b.ctx, grow)
		if err != nil {
			return 0, err
		}
		b.releases = append(b.releases, release)
		b.reserved += grow
	}
	return b.buffer.Write(p)
}

func (b *meteredBuffer) Bytes() []byte { return b.buffer.Bytes() }

func (b *meteredBuffer) release() {
	for _, release := range b.releases {
		release()
	}
	b.releases = nil
}
