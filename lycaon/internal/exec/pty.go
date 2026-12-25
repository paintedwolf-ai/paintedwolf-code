package exec

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/confine"
)

// Default pseudo-terminal geometry and environment.
const (
	DefaultPTYCols uint16 = 80
	DefaultPTYRows uint16 = 24
	DefaultTERM           = "xterm-256color"
)

// ErrPTYUnsupported marks a missing platform backend.
var ErrPTYUnsupported = errors.New("pty unsupported on this platform")

// ErrStopUnconfirmed marks a Close that could not deliver a termination signal
// the terminal's process cannot outlive. The process may still be running;
// Close released the terminal without waiting for it.
var ErrStopUnconfirmed = errors.New("pty close: the terminal's process could not be confirmed stopped")

// WinSize is a pty window size in character cells.
type WinSize struct {
	Cols uint16
	Rows uint16
}

// PTYOpts configures a pseudo-terminal subprocess.
type PTYOpts struct {
	Dir            string
	Timeout        time.Duration
	MaxOutputBytes int
	Env            []string
	InlineEnv      map[string]string
	Launch         LaunchPlan
	NoTimeout      bool
	WinSize        WinSize
	// PathExtra mirrors ExecOpts.PathExtra for interactive sessions.
	PathExtra []string
	// ServiceEnv mirrors ExecOpts.ServiceEnv.
	ServiceEnv []string
}

// PTY is a live pseudo-terminal attached to a child process.
type PTY interface {
	io.ReadWriteCloser
	Resize(size WinSize) error
	// Reader describes what reads the terminal now.
	Reader() (PTYReader, error)
	Wait() error
	Kill()
	Pid() int
	Cmd() *exec.Cmd
}

// PTYReader is what reads a terminal at one moment.
type PTYReader struct {
	// Group is the process group in front.
	Group int
	// LineMode reports that the terminal collects input into whole lines. Programs
	// that act on single keys, and shells at their prompt, turn it off.
	LineMode bool
}

// ptySession is the shared concrete PTY handle.
type ptySession struct {
	main        *os.File
	cmd         *exec.Cmd
	guard       runGuard
	cleanup     func()
	confinement *confine.Confinement

	waitOnce sync.Once
	waitErr  error
	mu       sync.Mutex
	closed   bool
}

func (p *ptySession) Read(b []byte) (int, error)  { return p.main.Read(b) }
func (p *ptySession) Write(b []byte) (int, error) { return p.main.Write(b) }

func (p *ptySession) Pid() int {
	if p.cmd == nil || p.cmd.Process == nil {
		return -1
	}
	return p.cmd.Process.Pid
}

func (p *ptySession) Cmd() *exec.Cmd { return p.cmd }

func (p *ptySession) Wait() error {
	p.waitOnce.Do(func() {
		if p.cmd != nil {
			if p.guard != nil {
				p.waitErr = p.guard.wait(p.cmd)
			} else {
				p.waitErr = p.cmd.Wait()
			}
		}
		p.waitErr = errors.Join(p.waitErr, p.confinement.SocketError())
	})
	return p.waitErr
}

// Kill terminates the terminal's whole session, SIGKILL after TerminateGrace.
func (p *ptySession) Kill() {
	if p.guard != nil {
		p.guard.terminate(p.cmd)
		return
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

func (p *ptySession) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()

	p.Kill()
	if p.guard != nil {
		waitDone := make(chan struct{})
		go func() {
			_ = p.Wait()
			close(waitDone)
		}()
		if !p.guard.confirmEnding(p.cmd, waitDone) {
			// Waiting on a leader whose exit or escalation could not be
			// confirmed could block for good. Hanging up the terminal is the
			// last request to exit; the handle settles whenever the leader does.
			err := p.closeMain()
			go func() {
				<-waitDone
				p.settle()
			}()
			return errors.Join(ErrStopUnconfirmed, err)
		}
		<-waitDone
		err := p.closeMain()
		p.settle()
		return err
	}
	_ = p.Wait()
	err := p.closeMain()
	p.settle()
	return err
}

func (p *ptySession) closeMain() error {
	if p.main == nil {
		return nil
	}
	return p.main.Close()
}

// settle releases the session's resources once its leader is reaped.
func (p *ptySession) settle() {
	_ = p.Wait()
	if p.cleanup != nil {
		p.cleanup()
	}
	if p.guard != nil {
		p.guard.release()
	}
}

func normalizeWinSize(size WinSize) WinSize {
	if size.Cols == 0 {
		size.Cols = DefaultPTYCols
	}
	if size.Rows == 0 {
		size.Rows = DefaultPTYRows
	}
	return size
}

func (o PTYOpts) toExecOpts() ExecOpts {
	return ExecOpts{
		Launch:         o.Launch,
		Dir:            o.Dir,
		Timeout:        o.Timeout,
		MaxOutputBytes: o.MaxOutputBytes,
		Env:            o.Env,
		InlineEnv:      o.InlineEnv,
		NoTimeout:      o.NoTimeout,
		PathExtra:      o.PathExtra,
		ServiceEnv:     o.ServiceEnv,
	}
}

// applyDefaultTERM stabilizes terminal behavior unless the caller sets TERM.
func applyDefaultTERM(env []string, providedEnv []string, inline map[string]string) []string {
	if _, ok := inline["TERM"]; ok {
		return env
	}
	for _, entry := range providedEnv {
		key, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(key, "TERM") {
			return env
		}
	}
	return replaceEnvKey(env, "TERM", DefaultTERM)
}

func replaceEnvKey(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	found := false
	for _, entry := range env {
		k, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(k, key) {
			if !found {
				out = append(out, key+"="+value)
				found = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !found {
		out = append(out, key+"="+value)
	}
	return out
}

func validatePTYCommand(name string) error {
	if strings.TrimSpace(name) == "" {
		return argv.ErrCommandRequired
	}
	if argv.ContainsShellMetacharacters(name) {
		return fmt.Errorf("%w: command name", argv.ErrShellMetacharacters)
	}
	return nil
}
