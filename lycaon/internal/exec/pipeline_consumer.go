package exec

import (
	"errors"
	"io"
	"os"
	"sync/atomic"
	"syscall"
	"time"
)

// consumerWriter witnesses rejection by this stage's actual output endpoint.
// A signal alone cannot distinguish a closed reader from an unrelated SIGPIPE.
type consumerWriter struct {
	dest io.Writer
	pipe *os.File
	// consumerEnded is closed once the stage that reads the pipe has ended.
	consumerEnded chan struct{}
	evidence      *consumerEvidence
}

type consumerEvidence struct {
	closed atomic.Bool
	host   func(error) bool
}

func (c *consumerEvidence) rejected(err error) bool {
	if c.host != nil {
		return c.host(err)
	}
	return errors.Is(err, syscall.EPIPE)
}

func (c *consumerEvidence) wrap(dest io.Writer) io.Writer {
	if dest == nil {
		return nil
	}
	return &consumerWriter{dest: dest, evidence: c}
}

func (w *consumerWriter) Write(p []byte) (int, error) {
	n, err := w.dest.Write(p)
	if err != nil && w.evidence.rejected(err) {
		w.evidence.closed.Store(true)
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

// limitWrites ends the writing into the next stage's pipe once that stage has ended
// too and the given time has passed: a program that it left can hold the pipe open
// and never read.
func (w *consumerWriter) limitWrites(within time.Duration, done <-chan struct{}) {
	select {
	case <-w.consumerEnded:
		_ = w.pipe.SetWriteDeadline(time.Now().Add(within))
	case <-done:
	}
}

func (c *consumerEvidence) expectedClosure(err error) bool {
	return c != nil && c.closed.Load() && (killedBySIGPIPE(err) || c.rejected(err))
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
