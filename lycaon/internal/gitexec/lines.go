package gitexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
)

// MaxLineBytes bounds one newline-delimited protocol line, not the stream.
const MaxLineBytes = 1 << 20

// LineWriter streams newline-delimited Git stdout lines to a callback without
// buffering the full command output in memory.
type LineWriter struct {
	ctx     context.Context
	consume func([]byte) error
	cancel  context.CancelFunc
	pending []byte
	err     error
}

// NewLineWriter creates a streaming line sink backed by consume.
// Line slices passed to consume are reused after the callback returns.
func NewLineWriter(consume func([]byte) error) *LineWriter {
	return &LineWriter{consume: consume}
}

// Write delivers complete newline-delimited lines to consume.
func (w *LineWriter) Write(p []byte) (int, error) {
	n := len(p)
	if w.consume == nil {
		w.fail(errors.New("git line consumer is required"))
		return n, nil
	}
	for len(p) > 0 && w.err == nil {
		if w.ctx != nil {
			if err := w.ctx.Err(); err != nil {
				w.fail(err)
				break
			}
		}
		end := bytes.IndexByte(p, '\n')
		chunk := len(p)
		if end >= 0 {
			chunk = end
		}
		if len(w.pending)+chunk > MaxLineBytes {
			w.fail(fmt.Errorf("git output line exceeds %d bytes", MaxLineBytes))
			break
		}
		w.pending = append(w.pending, p[:chunk]...)
		if end < 0 {
			break
		}
		line := bytes.TrimSuffix(w.pending, []byte{'\r'})
		if err := w.consume(line); err != nil {
			w.fail(err)
			break
		}
		w.pending = w.pending[:0]
		p = p[end+1:]
	}
	return n, nil
}

// Flush delivers any trailing line that did not end with a newline.
func (w *LineWriter) Flush() error {
	if w.err != nil {
		return w.err
	}
	if len(w.pending) == 0 {
		return nil
	}
	line := bytes.TrimSuffix(w.pending, []byte{'\r'})
	w.pending = w.pending[:0]
	if err := w.consume(line); err != nil {
		w.fail(err)
		return err
	}
	return nil
}

// Err returns the first consumer or line-length error observed while streaming.
func (w *LineWriter) Err() error {
	return w.err
}

func (w *LineWriter) fail(err error) {
	w.err = err
	if w.cancel != nil {
		w.cancel()
	}
}

// RunLines streams newline-delimited stdout lines to consume and returns separate
// stderr diagnostics, the exit code, and any execution or consumer error.
func RunLines(ctx context.Context, dir string, args []string, opts Opts, consume func([]byte) error) ([]byte, int, error) {
	if consume == nil {
		return nil, -1, errors.New("git line consumer is required")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := &LineWriter{ctx: runCtx, consume: consume, cancel: cancel}
	diagnostics, code, err := productionExecution().run(runCtx, dir, args, opts, w)
	if w.err != nil {
		return diagnostics, code, w.err
	}
	if err != nil {
		return diagnostics, code, err
	}
	if code == 0 {
		if flushErr := w.Flush(); flushErr != nil {
			return diagnostics, code, flushErr
		}
	}
	return diagnostics, code, nil
}
