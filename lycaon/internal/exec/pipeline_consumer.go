package exec

import (
	"errors"
	"io"
	"os"
	"sync/atomic"
	"syscall"
)

// consumerWriter witnesses rejection by this stage's actual output endpoint.
// A signal alone cannot distinguish a closed reader from an unrelated SIGPIPE.
type consumerWriter struct {
	dest   io.Writer
	pipe   *os.File
	closed atomic.Bool
}

func (w *consumerWriter) Write(p []byte) (int, error) {
	n, err := w.dest.Write(p)
	if err != nil && (isConsumerClosedError(err) || w.pipe != nil && errors.Is(err, syscall.EPIPE)) {
		w.closed.Store(true)
	}
	return n, err
}

// ReadFrom runs in os/exec's output copier. Pass EOF to the next stage as
// soon as the producer closes its output, even if it has not exited.
func (w *consumerWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.pipe != nil {
		defer func() { _ = w.pipe.Close() }()
	}
	return io.Copy(struct{ io.Writer }{w}, r)
}

func (w *consumerWriter) expectedClosure(err error) bool {
	return w != nil && w.closed.Load() && (killedBySIGPIPE(err) || isConsumerClosedError(err) || errors.Is(err, syscall.EPIPE))
}

// Before reaping a partial launch, drop all pending reader ends so a
// producer's output copier cannot block waiting for an unstarted consumer.
func closePipelineReaders(stages []wiredStage) {
	for i := range stages {
		if stages[i].stdout != nil {
			_ = stages[i].stdout.Close()
			stages[i].stdout = nil
		}
	}
}
