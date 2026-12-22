package portablepython

import (
	"io"
	"sync"

	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

const (
	// DefaultRetainedCaptureBytes bounds per-stream retained output in memory
	// for streaming command stages when no store limit is configured.
	DefaultRetainedCaptureBytes = 256 * 1024
)

// stageStreamWriter delivers raw guest bytes directly to a command stage sink
// with bounded backpressure while incrementally screening retained bytes using
// a sliding window of secretmatch.MaxSecretBytes so truncation only ever cuts
// already-screened content and memory remains bounded.
type stageStreamWriter struct {
	mu             sync.Mutex
	sink           io.Writer
	screener       pythonevidence.SecretScreener
	retentionLimit int
	overlapBytes   int
	screened       []byte
	pending        []byte
	redactedCount  int
	truncated      bool
	totalBytes     int64
	sinkErr        error
	finished       bool
}

func newStageStreamWriter(sink io.Writer, retentionLimit int, scr pythonevidence.SecretScreener) *stageStreamWriter {
	if retentionLimit <= 0 {
		retentionLimit = DefaultRetainedCaptureBytes
	}
	return &stageStreamWriter{
		sink:           sink,
		screener:       scr,
		retentionLimit: retentionLimit,
		overlapBytes:   secretmatch.MaxSecretBytes,
	}
}

func (w *stageStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var n int
	var err error
	if w.sink != nil {
		n, err = w.sink.Write(p)
	} else {
		n = len(p)
	}
	w.mu.Lock()
	if n > 0 {
		w.totalBytes += int64(n)
		w.appendForScreeningLocked(p[:n])
	}
	if err != nil {
		if w.sinkErr == nil {
			w.sinkErr = err
		}
	} else if n < len(p) {
		err = io.ErrShortWrite
		if w.sinkErr == nil {
			w.sinkErr = err
		}
	}
	w.mu.Unlock()
	return n, err
}

func (w *stageStreamWriter) appendForScreeningLocked(chunk []byte) {
	if len(w.screened) >= w.retentionLimit {
		w.truncated = true
		return
	}
	w.pending = append(w.pending, chunk...)
	if len(w.pending) < 2*w.overlapBytes {
		return
	}
	out, red := pythonevidence.ScreenText(w.screener, string(w.pending))
	w.redactedCount += red
	if len(out) <= w.overlapBytes {
		// Earlier redactions shortened the window below the overlap size;
		// keep the screened window as pending lookahead for subsequent writes.
		w.pending = append(w.pending[:0], out...)
		return
	}
	safe := len(out) - w.overlapBytes
	w.emitScreenedLocked(out[:safe])
	if len(w.screened) >= w.retentionLimit {
		w.truncated = true
		w.pending = nil
		return
	}
	w.pending = append(w.pending[:0], out[safe:]...)
}

func (w *stageStreamWriter) emitScreenedLocked(text string) {
	if len(text) == 0 {
		return
	}
	rem := w.retentionLimit - len(w.screened)
	if rem <= 0 {
		w.truncated = true
		return
	}
	if len(text) > rem {
		w.screened = append(w.screened, text[:rem]...)
		w.truncated = true
		return
	}
	w.screened = append(w.screened, text...)
}

// Finish screens any remaining pending bytes and seals the retained buffer.
func (w *stageStreamWriter) Finish() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.finished {
		return
	}
	w.finished = true
	if len(w.pending) > 0 {
		if len(w.screened) < w.retentionLimit {
			out, red := pythonevidence.ScreenText(w.screener, string(w.pending))
			w.redactedCount += red
			w.emitScreenedLocked(out)
		} else {
			w.truncated = true
		}
		w.pending = nil
	}
}

func (w *stageStreamWriter) PreviewString() string {
	if w == nil {
		return ""
	}
	w.Finish()
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.screened)
}

func (w *stageStreamWriter) RedactedCount() int {
	if w == nil {
		return 0
	}
	w.Finish()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.redactedCount
}

func (w *stageStreamWriter) Truncated() bool {
	if w == nil {
		return false
	}
	w.Finish()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.truncated
}

func (w *stageStreamWriter) SinkErr() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sinkErr
}

func (w *stageStreamWriter) Used() bool {
	return w != nil && w.sink != nil
}

func (w *stageStreamWriter) Delivered() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sink != nil && w.sinkErr == nil
}

func deliverFastPathStreams(req ToolRequest, resp *ToolResponse) {
	if resp == nil {
		return
	}
	if req.StageStreams.Stdout != nil {
		resp.StageStdoutUsed = true
		if resp.Stdout != "" {
			n, err := io.WriteString(req.StageStreams.Stdout, resp.Stdout)
			if err != nil {
				resp.StageStdoutErr = err
			} else if n < len(resp.Stdout) {
				resp.StageStdoutErr = io.ErrShortWrite
			} else {
				resp.StageStdoutDelivered = true
			}
		} else {
			resp.StageStdoutDelivered = true
		}
	}
	if req.StageStreams.Stderr != nil {
		resp.StageStderrUsed = true
		if resp.Stderr != "" {
			n, err := io.WriteString(req.StageStreams.Stderr, resp.Stderr)
			if err != nil {
				resp.StageStderrErr = err
			} else if n < len(resp.Stderr) {
				resp.StageStderrErr = io.ErrShortWrite
			} else {
				resp.StageStderrDelivered = true
			}
		} else {
			resp.StageStderrDelivered = true
		}
	}
}
