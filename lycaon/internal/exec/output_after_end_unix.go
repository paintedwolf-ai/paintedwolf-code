//go:build unix

package exec

import (
	"cmp"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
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
	// cut says that the copying ended at the wait's limit, before the output did.
	cut bool
	// rest is how much may still be read after that.
	rest   int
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

// next is the writer into a next stage's pipe, or nil.
func (r *outputReader) next() *consumerWriter {
	if to, ok := r.to.(*consumerWriter); ok && to.pipe != nil {
		return to
	}
	return nil
}

func (r *outputReader) copy() {
	defer func() { _ = r.from.Close() }()
	_, err := io.Copy(r.to, r)
	onward := r.cut
	if r.next() != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		onward, err = true, nil // nobody reads the next stage's pipe
	}
	r.copied <- err
	for onward {
		_, err := io.Copy(io.Discard, r.from)
		onward = errors.Is(err, os.ErrDeadlineExceeded) // the limit for the reading above
		_ = r.from.SetReadDeadline(time.Time{})
	}
}

func (r *outputReader) Read(p []byte) (int, error) {
	if r.cut {
		return r.readRest(p)
	}
	n, err := r.from.Read(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		r.cut, r.rest = true, pipeCapacity
		_ = r.from.SetReadDeadline(time.Time{}) // the reads that follow do not wait
		return r.readRest(p)
	}
	return n, err
}

// pipeCapacity is the most that a pipe holds by default.
const pipeCapacity = 64 << 10

// readRest reads what was in the pipe at the limit: a command that ended long ago
// has written it, though its reader comes to it only now.
func (r *outputReader) readRest(p []byte) (int, error) {
	if p = p[:min(len(p), r.rest)]; len(p) == 0 {
		return 0, io.EOF
	}
	conn, err := r.from.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	var readErr error
	if err := conn.Read(func(fd uintptr) bool {
		n, readErr = syscall.Read(int(fd), p)
		return true
	}); err != nil {
		return 0, err
	}
	if n <= 0 {
		r.cut = readErr != nil // otherwise the output ended by itself
		return 0, io.EOF
	}
	r.rest -= n
	return n, nil
}

// wait returns once the output has ended, or once the command has for the given
// time, as exec.Cmd.Wait does with its WaitDelay. Like that one it returns only
// after the last write to the command's writers: at the limit it ends the reading,
// which a program can hold up, and then waits for what was read to be written. Into
// the pipe of a next stage that has ended too, a program can hold up the writing as
// well, so that ends in the same way.
func (k *keptOutput) wait(within time.Duration) error {
	if within > 0 {
		done := make(chan struct{})
		defer close(done)
		for _, reader := range k.readers {
			if next := reader.next(); next != nil {
				go next.limitWrites(within, done)
			}
		}
		limit := time.AfterFunc(within, func() {
			for _, reader := range k.readers {
				_ = reader.from.SetReadDeadline(time.Now())
			}
		})
		defer limit.Stop()
	}
	var first error
	cut := false
	for _, reader := range k.readers {
		err := <-reader.copied
		first = cmp.Or(first, err)
		cut = cut || reader.cut
	}
	if cut {
		return exec.ErrWaitDelay
	}
	return first
}
