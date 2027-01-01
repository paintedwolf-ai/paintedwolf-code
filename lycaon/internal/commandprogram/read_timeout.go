package commandprogram

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/personwait"
)

var errReadTimedOut = errors.New("read timer expired")

func readTimeoutDuration(bound BoundArgv) (time.Duration, bool, bool) {
	option, timed := bound.Last("-t")
	if !timed {
		return 0, false, true
	}
	value := option.Values[0].Value
	duration, valid := ParseDuration(value)
	return duration, true, valid && !strings.ContainsAny(value, "smhd")
}

// readWithin reads the record until the duration ends; what came by then is the
// record. Time the input waits on a person does not count.
func (reader recordReader) readWithin(ctx context.Context, duration time.Duration, source string, option, command Fields, clock Clock, wait *ExecutionWait) (inputRecord, error) {
	readCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	readCtx, budget := personwait.Limit(readCtx, clock, duration, func() { cancel(errReadTimedOut) })
	defer budget.Close()
	defer wait.Deadline(budget.End, strings.Join(command.Values(), " "))()
	defer wait.holdDuration(source, option, budget.End, "")()
	record, err := reader.read(readCtx)
	if errors.Is(context.Cause(readCtx), errReadTimedOut) {
		record.timedOut, err = true, nil
	}
	return record, err
}

// contextInput cancels one read without closing its inherited descriptor.
type contextInput interface {
	ReadContext(context.Context, []byte) (int, error)
}

func readContext(ctx context.Context, input io.Reader, b []byte) (int, error) {
	if reader, ok := input.(contextInput); ok {
		return reader.ReadContext(ctx, b)
	}
	return input.Read(b)
}

func inputReady(input io.Reader) bool {
	switch input := input.(type) {
	case interface{ InputReady() bool }:
		return input.InputReady()
	case interface{ Len() int }:
		return true
	case interface{ Stat() (fs.FileInfo, error) }:
		info, err := input.Stat()
		return err == nil && info.Mode().IsRegular()
	default:
		return false
	}
}
