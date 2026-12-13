package portablepython

import (
	"io"
	"sync"
)

// stageStreamWriter delivers raw guest bytes directly to a command stage sink
// with bounded backpressure while retaining only a bounded in-memory preview
// for model-facing screening and evidence.
type stageStreamWriter struct {
	mu           sync.Mutex
	sink         io.Writer
	previewLimit int
	preview      []byte
	truncated    bool
	totalBytes   int64
	sinkErr      error
}

func newStageStreamWriter(sink io.Writer, previewLimit int) *stageStreamWriter {
	if previewLimit <= 0 {
		previewLimit = DefaultInlineBudgetBytes + 1
	}
	return &stageStreamWriter{
		sink:         sink,
		previewLimit: previewLimit,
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
		if len(w.preview) < w.previewLimit {
			take := min(n, w.previewLimit-len(w.preview))
			w.preview = append(w.preview, p[:take]...)
			if take < n {
				w.truncated = true
			}
		} else {
			w.truncated = true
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
	return string(w.preview)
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
