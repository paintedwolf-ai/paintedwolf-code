package portablepython

import (
	"io"
	"sync"
)

const (
	// DefaultRetainedCaptureBytes bounds per-stream retention capture in memory
	// for streaming command stages when no store limit is configured.
	DefaultRetainedCaptureBytes = 256 * 1024
	// secretBoundarySlack extends capture slightly beyond the retention cutoff
	// so secret screening sees tokens spanning the cutoff before trimming.
	secretBoundarySlack = 4096
)

// stageStreamWriter delivers raw guest bytes directly to a command stage sink
// with bounded backpressure while retaining a bounded capture (up to
// retentionLimit + boundary slack) for secret screening before inline/retention
// slicing.
type stageStreamWriter struct {
	mu             sync.Mutex
	sink           io.Writer
	retentionLimit int
	captureCap     int
	captured       []byte
	truncated      bool
	totalBytes     int64
	sinkErr        error
}

func newStageStreamWriter(sink io.Writer, retentionLimit int) *stageStreamWriter {
	if retentionLimit <= 0 {
		retentionLimit = DefaultRetainedCaptureBytes
	}
	return &stageStreamWriter{
		sink:           sink,
		retentionLimit: retentionLimit,
		captureCap:     retentionLimit + secretBoundarySlack,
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
		if w.totalBytes > int64(w.retentionLimit) {
			w.truncated = true
		}
		if len(w.captured) < w.captureCap {
			take := min(n, w.captureCap-len(w.captured))
			w.captured = append(w.captured, p[:take]...)
		}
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

func (w *stageStreamWriter) PreviewString() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.captured)
}

func (w *stageStreamWriter) RetentionLimit() int {
	if w == nil {
		return 0
	}
	return w.retentionLimit
}

func (w *stageStreamWriter) Truncated() bool {
	if w == nil {
		return false
	}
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
	if req.StageStdout != nil {
		resp.StageStdoutUsed = true
		if resp.Stdout != "" {
			n, err := io.WriteString(req.StageStdout, resp.Stdout)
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
	if req.StageStderr != nil {
		resp.StageStderrUsed = true
		if resp.Stderr != "" {
			n, err := io.WriteString(req.StageStderr, resp.Stderr)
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
