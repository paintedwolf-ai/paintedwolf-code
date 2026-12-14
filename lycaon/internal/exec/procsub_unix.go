//go:build unix

package exec

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// BindProcessSubstitutions materializes one named pipe (FIFO) in scratchDir
// per stream, starts background relays between each FIFO and its in-memory
// stream, and returns the FIFO paths in stream order along with a deterministic
// cleanup function.
func BindProcessSubstitutions(scratchDir string, streams []ProcessSubstitutionStream) ([]string, func(), error) {
	if len(streams) == 0 {
		return nil, func() {}, nil
	}
	baseDir := strings.TrimSpace(scratchDir)
	if baseDir != "" {
		if err := os.MkdirAll(baseDir, 0o700); err != nil {
			return nil, nil, err
		}
		if resolved, err := filepath.EvalSymlinks(baseDir); err == nil && resolved != "" {
			baseDir = resolved
		}
	}
	dir, err := os.MkdirTemp(baseDir, "pw-procsub-*")
	if err != nil {
		return nil, nil, err
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != "" {
		dir = resolved
	}
	// Prepare the whole binding before starting any relay. In particular a
	// later setup failure must not leave an earlier input blocked in open.
	paths := make([]string, len(streams))
	outputs := make([]*outputFIFO, len(streams))
	for i, stream := range streams {
		path := filepath.Join(dir, fmt.Sprintf("fd-%d", i))
		paths[i] = path
		outputs[i], err = prepareFIFO(path, stream)
		if err != nil {
			for _, out := range outputs {
				if out != nil {
					out.close()
				}
			}
			_ = os.RemoveAll(dir)
			return nil, nil, err
		}
	}
	var closing atomic.Bool
	var wg sync.WaitGroup
	for i, s := range streams {
		if out := outputs[i]; out != nil {
			wg.Go(func() {
				err := out.drain(s.Writer)
				_ = s.Writer.CloseWithError(err)
			})
		} else if s.Reader != nil {
			wg.Go(func() {
				defer func() { _ = s.Reader.Close() }()
				f, err := openFIFO(paths[i], unix.O_WRONLY)
				if err != nil {
					return
				}
				if !closing.Load() {
					_, _ = io.Copy(f, s.Reader)
				}
				_ = f.Close()
			})
		}
	}
	cleanup := sync.OnceFunc(func() {
		closing.Store(true)
		for i, s := range streams {
			if out := outputs[i]; out != nil {
				_ = out.stop.Close()
			} else if s.Reader != nil {
				_ = s.Reader.Close()
				wakeFIFO(paths[i])
			}
		}
		wg.Wait()
		_ = os.RemoveAll(dir)
	})
	return paths, cleanup, nil
}

func prepareFIFO(path string, stream ProcessSubstitutionStream) (*outputFIFO, error) {
	if (stream.Reader == nil) == (stream.Writer == nil) {
		return nil, errors.New("process substitution requires exactly one endpoint")
	}
	if err := unix.Mkfifo(path, 0o600); err != nil {
		return nil, err
	}
	if stream.Writer != nil {
		return openOutputFIFO(path)
	}
	return nil, nil
}

// The child can write and exit before the relay runs. Pin the read end before
// publishing its path, without a dummy writer that would delay an empty EOF.
type outputFIFO struct {
	reader, done, stop *os.File
}

func openOutputFIFO(path string) (*outputFIFO, error) {
	f, err := openFIFO(path, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	done, stop, err := os.Pipe()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	out := &outputFIFO{reader: f, done: done, stop: stop}
	if runtime.GOOS != "linux" && max(f.Fd(), done.Fd()) >= unix.FD_SETSIZE {
		out.close()
		return nil, unix.EMFILE
	}
	return out, nil
}

func (o *outputFIFO) close() {
	_ = o.reader.Close()
	_ = o.done.Close()
	_ = o.stop.Close()
}

func (o *outputFIFO) drain(dst io.Writer) error {
	defer func() { _ = o.reader.Close() }()
	defer func() { _ = o.done.Close() }()
	// Wait before the first read, which otherwise returns EOF if the child
	// hasn't opened the FIFO yet. Even on cleanup, drain any buffered bytes.
	fd, done := int(o.reader.Fd()), int(o.done.Fd())
	for {
		err := waitOutputFIFO(fd, done)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = io.Copy(dst, o.reader)
		return err
	}
}

func waitOutputFIFO(fd, done int) error {
	if runtime.GOOS == "linux" {
		// Linux poll reports hangup only after a writer has connected.
		// Unlike select it also accepts descriptors beyond FD_SETSIZE.
		if fd < 0 || fd > math.MaxInt32 || done < 0 || done > math.MaxInt32 {
			return unix.EBADF
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}, {Fd: int32(done), Events: unix.POLLIN}}
		_, err := unix.Poll(fds, -1)
		return err
	}
	// Darwin select observes the first writer close even with no data.
	var read unix.FdSet
	read.Set(fd)
	read.Set(done)
	_, err := unix.Select(max(fd, done)+1, &read, nil, nil, nil)
	return err
}

func openFIFO(path string, mode int) (*os.File, error) {
	for {
		fd, err := unix.Open(path, mode|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if mode&unix.O_NONBLOCK != 0 {
			if err := unix.SetNonblock(fd, false); err != nil {
				_ = unix.Close(fd)
				return nil, err
			}
		}
		return os.NewFile(uintptr(fd), path), nil
	}
}

func wakeFIFO(path string) {
	if fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK, 0); err == nil {
		_ = unix.Close(fd)
	}
}
