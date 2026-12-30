package commandprogram

import (
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

const closeScopeWait = 50 * time.Millisecond

type readDeadliner interface {
	SetReadDeadline(time.Time) error
}

type orphanInput struct {
	done chan struct{}
	buf  []byte
}

var (
	orphanInputMu sync.Mutex
	orphanInputs  = map[any]*orphanInput{}
)

func orphanKey(src io.Reader) (any, bool) {
	if src == nil {
		return nil, false
	}
	t := reflect.TypeOf(src)
	if t == nil || !t.Comparable() {
		return nil, false
	}
	return src, true
}

func registerOrphanInput(src io.Reader, done chan struct{}) {
	key, ok := orphanKey(src)
	if !ok {
		return
	}
	orphanInputMu.Lock()
	entry := orphanInputs[key]
	if entry == nil {
		entry = &orphanInput{done: done}
		orphanInputs[key] = entry
	} else {
		entry.done = done
	}
	orphanInputMu.Unlock()
}

func stashOrphanBytes(src io.Reader, data []byte) {
	if len(data) == 0 {
		return
	}
	key, ok := orphanKey(src)
	if !ok {
		return
	}
	orphanInputMu.Lock()
	entry := orphanInputs[key]
	if entry == nil {
		entry = &orphanInput{}
		orphanInputs[key] = entry
	}
	entry.buf = append(entry.buf, data...)
	orphanInputMu.Unlock()
}

func readFromOrphan(ctx context.Context, src io.Reader, p []byte) (int, bool, error) {
	key, ok := orphanKey(src)
	if !ok {
		return 0, false, nil
	}
	for {
		orphanInputMu.Lock()
		entry := orphanInputs[key]
		if entry == nil {
			orphanInputMu.Unlock()
			return 0, false, nil
		}
		done := entry.done
		if done != nil {
			select {
			case <-done:
				entry.done = nil
			default:
				orphanInputMu.Unlock()
				select {
				case <-ctx.Done():
					return 0, true, ctx.Err()
				case <-done:
				}
				continue
			}
		}
		if len(entry.buf) > 0 {
			n := copy(p, entry.buf)
			entry.buf = entry.buf[n:]
			if len(entry.buf) == 0 {
				delete(orphanInputs, key)
			}
			orphanInputMu.Unlock()
			return n, true, nil
		}
		delete(orphanInputs, key)
		orphanInputMu.Unlock()
		return 0, false, nil
	}
}

// OSFileInput is a scope-held input that can materialize a shared OS pipe read
// descriptor for external processes launched within that scope.
type OSFileInput interface {
	MaterializeOSFile() (*os.File, error)
}

// sharedInput holds an input opened by a scope (pipeline stage, redirect,
// here-document, or process substitution). Callers inside the scope borrow it
// as an io.Reader and never close it; only the opening scope calls closeScope.
// When the first external process in the scope requests an OS descriptor via
// MaterializeOSFile, the scope promotes the input to one OS pipe fed by one
// copier goroutine so every subsequent reader in the scope shares the same
// kernel read offset.
type sharedInput struct {
	mu          sync.Mutex
	src         io.Reader
	closeSrc    func() error
	osRead      *os.File
	osWrite     *os.File
	scopeCtx    context.Context
	cancel      context.CancelFunc
	copierDone  chan struct{}
	copyErr     error
	closed      bool
	activeReads int
	srcClosed   bool
	srcCloseErr error
}

func newSharedInput(src io.Reader, closeSrc func() error) *sharedInput {
	if src == nil {
		src = NullInput()
	}
	return &sharedInput{src: src, closeSrc: closeSrc}
}

func (s *sharedInput) closeOSWrite() {
	s.mu.Lock()
	w := s.osWrite
	s.osWrite = nil
	s.mu.Unlock()
	if w != nil {
		_ = w.Close()
	}
}

func (s *sharedInput) releaseSourceRead() {
	s.mu.Lock()
	s.activeReads--
	var closeSrc func() error
	if s.activeReads == 0 && s.closed && !s.srcClosed {
		s.srcClosed = true
		closeSrc = s.closeSrc
		s.closeSrc = nil
	}
	s.mu.Unlock()
	if closeSrc == nil {
		return
	}
	if err := closeSrc(); err != nil {
		s.mu.Lock()
		s.srcCloseErr = err
		s.mu.Unlock()
	}
}

func (s *sharedInput) Read(p []byte) (int, error) {
	return s.read(context.Background(), p, nil)
}

func (s *sharedInput) ReadContext(ctx context.Context, p []byte) (int, error) {
	return s.read(ctx, p, nil)
}

func (s *sharedInput) read(ctx context.Context, p []byte, wait *ExecutionWait) (int, error) {
	s.mu.Lock()
	osRead := s.osRead
	scopeCtx := s.scopeCtx
	if osRead != nil {
		s.mu.Unlock()
		n, err := descriptors.ReadFileContext(ctx, scopeCtx, osRead, p)
		if errors.Is(err, io.EOF) {
			s.mu.Lock()
			copyErr := s.copyErr
			s.mu.Unlock()
			if copyErr != nil {
				return n, copyErr
			}
		}
		return n, err
	}
	if s.closed {
		s.mu.Unlock()
		return 0, io.EOF
	}
	s.activeReads++
	src := s.src
	s.mu.Unlock()
	defer s.releaseSourceRead()
	if wait != nil {
		if pc, ok := src.(pipeConsumer); ok {
			pc.wait = wait
			src = pc
		}
	}
	if n, handled, err := readFromOrphan(ctx, src, p); handled {
		return n, err
	}
	return readContext(ctx, src, p)
}

func (s *sharedInput) InputReady() bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return true
	}
	osRead := s.osRead
	if osRead != nil {
		s.mu.Unlock()
		return descriptors.FileReady(osRead)
	}
	s.activeReads++
	src := s.src
	s.mu.Unlock()
	defer s.releaseSourceRead()
	return inputReady(src)
}

// SettledSourceMappings delegates to the underlying pipe until the input is
// promoted to an OS pipe, after which no mappings are reported.
func (s *sharedInput) SettledSourceMappings(ctx context.Context) ([]toolcontract.StreamSourceMapping, error) {
	s.mu.Lock()
	if s.osRead != nil || s.closed {
		s.mu.Unlock()
		return nil, nil
	}
	s.activeReads++
	src := s.src
	s.mu.Unlock()
	defer s.releaseSourceRead()
	mapped, ok := src.(MappedInput)
	if !ok {
		return nil, nil
	}
	return mapped.SettledSourceMappings(ctx)
}

// PipeIdentity delegates to the underlying pipe until the input is promoted to
// an OS pipe.
func (s *sharedInput) PipeIdentity() any {
	s.mu.Lock()
	if s.osRead != nil || s.closed {
		s.mu.Unlock()
		return nil
	}
	src := s.src
	s.mu.Unlock()
	if p, ok := src.(StreamPipeIdentity); ok {
		return p.PipeIdentity()
	}
	return nil
}

// MaterializeOSFile returns the shared OS pipe read end for this scope,
// starting a single scope-bound copier on first call.
func (s *sharedInput) MaterializeOSFile() (*os.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	if s.osRead != nil {
		return s.osRead, nil
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	copyCtx, cancel := context.WithCancel(context.Background())
	copierDone := make(chan struct{})
	s.osRead = r
	s.osWrite = w
	s.scopeCtx = copyCtx
	s.cancel = cancel
	s.copierDone = copierDone
	s.activeReads++
	src := s.src
	go func() {
		var sourceErr error
		defer func() {
			if sourceErr != nil {
				s.mu.Lock()
				if !s.closed {
					s.copyErr = sourceErr
				}
				s.mu.Unlock()
			}
			s.closeOSWrite()
			s.releaseSourceRead()
			close(copierDone)
		}()
		var buf [32 << 10]byte
		for {
			s.mu.Lock()
			if s.closed || copyCtx.Err() != nil {
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			n, handled, rerr := readFromOrphan(copyCtx, src, buf[:])
			if !handled {
				n, rerr = readContext(copyCtx, src, buf[:])
			}
			s.mu.Lock()
			closed := s.closed
			ownsSrc := s.closeSrc != nil
			s.mu.Unlock()
			if n > 0 {
				if closed {
					if !ownsSrc {
						stashOrphanBytes(src, buf[:n])
					}
					return
				}
				if _, werr := writeAll(w, buf[:n]); werr != nil {
					s.mu.Lock()
					closedNow := s.closed
					ownsNow := s.closeSrc != nil
					s.mu.Unlock()
					if closedNow && !ownsNow {
						stashOrphanBytes(src, buf[:n])
					}
					// Early consumer closure (EPIPE) or scope close (os.ErrClosed) is not a source error.
					return
				}
			}
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) && copyCtx.Err() == nil {
					sourceErr = rerr
				}
				return
			}
		}
	}()
	return r, nil
}

// sourceErr reports any non-EOF read error observed by the OS-pipe copier.
// It returns immediately without waiting on a silent producer; when an external
// process drained the OS pipe to EOF, the copier recorded sourceErr before
// closing the pipe's write end.
func (s *sharedInput) sourceErr() error {
	s.mu.Lock()
	err := s.copyErr
	s.mu.Unlock()
	return err
}

// closeScope ends the scope's input: cancels any copier, closes both ends of
// the OS pipe (waking any blocked write even if a surviving descendant holds
// the read end open), wakes a blocked source read via deadline when supported,
// and closes the underlying source once no active reader remains. Only a source
// whose blocked read cannot be woken by context cancellation or read deadline
// is left behind, and any late bytes read from an unowned source are preserved
// for the next reader.
func (s *sharedInput) closeScope() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	osRead := s.osRead
	cancel := s.cancel
	copierDone := s.copierDone
	src := s.src
	ownsSrc := s.closeSrc != nil
	closeNow := s.activeReads == 0 && !s.srcClosed
	var closeSrc func() error
	if closeNow {
		s.srcClosed = true
		closeSrc = s.closeSrc
		s.closeSrc = nil
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.closeOSWrite()
	var err error
	if osRead != nil {
		err = errors.Join(err, osRead.Close())
	}
	if closeNow {
		if closeSrc != nil {
			err = errors.Join(err, closeSrc())
		}
		return err
	}
	if copierDone != nil {
		var deadlineSet bool
		var deadliner readDeadliner
		if d, ok := src.(readDeadliner); ok {
			if d.SetReadDeadline(time.Unix(1, 0)) == nil {
				deadlineSet = true
				deadliner = d
			}
		}
		timer := time.NewTimer(closeScopeWait)
		select {
		case <-copierDone:
			if !timer.Stop() {
				<-timer.C
			}
			if deadlineSet && !ownsSrc {
				_ = deadliner.SetReadDeadline(time.Time{})
			}
		case <-timer.C:
			if !ownsSrc {
				registerOrphanInput(src, copierDone)
			}
		}
	}
	s.mu.Lock()
	srcErr := s.srcCloseErr
	s.srcCloseErr = nil
	s.mu.Unlock()
	return errors.Join(err, srcErr)
}

type activitySharedInput struct {
	shared *sharedInput
	wait   *ExecutionWait
}

func (a activitySharedInput) Read(p []byte) (int, error) {
	return a.shared.read(context.Background(), p, a.wait)
}

func (a activitySharedInput) ReadContext(ctx context.Context, p []byte) (int, error) {
	return a.shared.read(ctx, p, a.wait)
}

func (a activitySharedInput) InputReady() bool { return a.shared.InputReady() }

func (a activitySharedInput) SettledSourceMappings(ctx context.Context) ([]toolcontract.StreamSourceMapping, error) {
	return a.shared.SettledSourceMappings(ctx)
}

func (a activitySharedInput) PipeIdentity() any { return a.shared.PipeIdentity() }

func (a activitySharedInput) MaterializeOSFile() (*os.File, error) {
	return a.shared.MaterializeOSFile()
}

func (a activitySharedInput) sourceErr() error { return a.shared.sourceErr() }

type inputSourceError interface {
	sourceErr() error
}

// applyEffectiveInputError checks whether the effective input stream observed a
// non-EOF copier read failure and, if so, marks the call outcome so publication
// is prevented and control fails while preserving the child's actual result.
func applyEffectiveInputError(input io.Reader, call *CallOutcome) error {
	src, ok := input.(inputSourceError)
	if !ok {
		return nil
	}
	inputErr := src.sourceErr()
	if inputErr == nil {
		return nil
	}
	call.inputFailed = true
	return inputErr
}

func writeAll(w io.Writer, data []byte) (int, error) {
	total := 0
	for total < len(data) {
		n, err := w.Write(data[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
