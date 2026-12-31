package commandprogram

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
	"time"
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
// record.
func (reader recordReader) readWithin(ctx context.Context, duration time.Duration, command Fields, clock Clock, wait *ExecutionWait) (inputRecord, error) {
	until := clock.Now().Add(duration)
	readCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	restore := wait.Deadline(until, strings.Join(command.Values(), " "))
	defer restore()
	stop := clock.AfterFunc(duration, func() { cancel(errReadTimedOut) })
	defer stop()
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
