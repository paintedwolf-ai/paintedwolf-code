//go:build unix

package exec

import (
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"time"
)

// keptOutput carries a command's output to its writers in place of os/exec, whose
// readers close soon after the command's own end: a program that the command left
// running would then be ended by its next line. This one reads on for as long as a
// program holds the output.
type keptOutput struct {
	readers []*outputReader
	// theirs are the ends that the command inherits.
	theirs []*os.File
}

type outputReader struct {
	from *os.File
	to   io.Writer
	// ended is set once nobody waits for the command's output any more.
	ended  atomic.Bool
	copied chan error
}

// keepOutput gives cmd pipes of its own for the writers that are not files.
func keepOutput(cmd *exec.Cmd) (*keptOutput, error) {
	kept := &keptOutput{}
	wire := func(to io.Writer) (io.Writer, error) {
		if _, file := to.(*os.File); file || to == nil {
			return to, nil
		}
		from, into, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		kept.theirs = append(kept.theirs, into)
		kept.readers = append(kept.readers, &outputReader{from: from, to: to, copied: make(chan error, 1)})
		return into, nil
	}
	both := sameWriter(cmd.Stdout, cmd.Stderr)
	stdout, err := wire(cmd.Stdout)
	if err != nil {
		return nil, err
	}
	stderr := stdout
	if !both {
		if stderr, err = wire(cmd.Stderr); err != nil {
			kept.discard()
			return nil, err
		}
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return kept, nil
}

// sameWriter reports one writer for both streams, which then share a pipe so that
// their lines keep their order.
func sameWriter(a, b io.Writer) (same bool) {
	defer func() { _ = recover() }() // writers of an uncomparable type
	return a == b
}

func (k *keptOutput) discard() {
	for _, file := range k.theirs {
		_ = file.Close()
	}
	for _, reader := range k.readers {
		_ = reader.from.Close()
	}
}

func (k *keptOutput) started() {
	for _, file := range k.theirs {
		_ = file.Close()
	}
	for _, reader := range k.readers {
		go reader.copy()
	}
}

func (r *outputReader) copy() {
	defer func() { _ = r.from.Close() }()
	_, err := io.Copy(r.to, r)
	r.copied <- err
	if r.ended.Load() {
		_, _ = io.Copy(io.Discard, r.from)
	}
}

func (r *outputReader) Read(p []byte) (int, error) {
	n, err := r.from.Read(p)
	if r.ended.Load() {
		return 0, io.EOF
	}
	return n, err
}

// wait returns once the output has ended, or once the command has for the given
// time, as exec.Cmd.Wait does with its WaitDelay.
func (k *keptOutput) wait(within time.Duration) error {
	var late <-chan time.Time
	if within > 0 {
		timer := time.NewTimer(within)
		defer timer.Stop()
		late = timer.C
	}
	var first error
	for _, reader := range k.readers {
		select {
		case err := <-reader.copied:
			if first == nil {
				first = err
			}
		case <-late:
			for _, open := range k.readers {
				open.ended.Store(true)
			}
			return exec.ErrWaitDelay
		}
	}
	return first
}
