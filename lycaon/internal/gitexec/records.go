package gitexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
)

// MaxRecordBytes bounds one delimited protocol record, not the stream.
const MaxRecordBytes = 1 << 20

// RunRecords delivers NUL-delimited stdout records; stderr remains diagnostic.
// Record slices expire after the callback; errors invalidate accumulated results.
func RunRecords(ctx context.Context, dir string, args []string, opts Opts, consume func([]byte) error) error {
	w := &recordWriter{consume: consume}
	diagnostics, code, err := w.run(ctx, dir, args, opts)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("git enumeration exited %d: %s", code, diagnostics)
	}
	if len(w.pending) != 0 {
		return errors.New("git enumeration ended inside a record")
	}
	return nil
}

// RunLines delivers stdout lines and returns stderr and the exit code.
// Line slices expire after the callback; errors invalidate accumulated results.
func RunLines(ctx context.Context, dir string, args []string, opts Opts, consume func([]byte) error) ([]byte, int, error) {
	w := NewLineWriter(consume)
	diagnostics, code, err := w.run(ctx, dir, args, opts)
	if err == nil && code == 0 {
		err = w.Flush()
	}
	return diagnostics, code, err
}

// LineWriter is a stdout sink that delivers lines without holding the stream.
type LineWriter struct{ recordWriter }

// NewLineWriter creates a sink for RunTo; Flush must follow the run.
func NewLineWriter(consume func([]byte) error) *LineWriter {
	return &LineWriter{recordWriter{consume: consume, delimiter: '\n'}}
}

// Flush delivers a last line without a newline and reports the first failure.
func (w *LineWriter) Flush() error {
	if w.err == nil && len(w.pending) != 0 {
		w.err = w.consume(w.pending)
		w.pending = nil
	}
	return w.err
}

type recordWriter struct {
	consume   func([]byte) error
	delimiter byte
	cancel    context.CancelFunc
	pending   []byte
	err       error
}

func (w *recordWriter) run(ctx context.Context, dir string, args []string, opts Opts) ([]byte, int, error) {
	if w.consume == nil {
		return nil, -1, errors.New("git record consumer is required")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	w.cancel = cancel
	diagnostics, code, err := productionExecution().run(runCtx, dir, args, opts, w)
	if w.err != nil {
		err = w.err
	}
	return diagnostics, code, err
}

func (w *recordWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && w.err == nil {
		end := bytes.IndexByte(p, w.delimiter)
		chunk := len(p)
		if end >= 0 {
			chunk = end
		}
		if len(w.pending)+chunk > MaxRecordBytes {
			w.fail(fmt.Errorf("git record exceeds %d bytes", MaxRecordBytes))
			break
		}
		w.pending = append(w.pending, p[:chunk]...)
		if end < 0 {
			break
		}
		if err := w.consume(w.pending); err != nil {
			w.fail(err)
			break
		}
		w.pending = w.pending[:0]
		p = p[end+1:]
	}
	return n, nil
}

func (w *recordWriter) fail(err error) {
	w.err = err
	if w.cancel != nil {
		w.cancel()
	}
}
