package documentcore

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCoreExitClosesTheEngineAndSaysHow(t *testing.T) {
	engine := coreForTest(t)
	callForTest(t, engine, Request{Action: "open", Handle: 1, Client: 1})
	testutil.FailErr(t, "kill core", engine.proc.cmd.Process.Kill())
	<-engine.proc.done

	_, err := engine.Call(t.Context(), Request{Action: "inspect", Handle: 1})
	var exit *ExitError
	if !errors.As(err, &exit) || !errors.Is(err, ErrExited) {
		t.Fatalf("call after the core died = %v, want an ExitError", err)
	}
	if !strings.Contains(exit.Status, "killed") {
		t.Fatalf("exit status = %q, want the signal that ended it", exit.Status)
	}
	if !engine.Closed() {
		t.Fatal("engine still reports open after its process ended")
	}
}

func TestClosingTheEngineIsNotReportedAsACrash(t *testing.T) {
	engine, err := New(t.Context())
	testutil.FailErr(t, "start core", err)
	testutil.FailErr(t, "close core", engine.Close(t.Context()))
	_, err = engine.Call(t.Context(), Request{Action: "open", Handle: 1, Client: 1})
	var exit *ExitError
	if !errors.Is(err, ErrExited) || errors.As(err, &exit) {
		t.Fatalf("call after close = %v, want ErrExited without a crash report", err)
	}
}

func TestVerifyRoundTripsADocument(t *testing.T) {
	verified, err := Verify(t.Context())
	testutil.FailErr(t, "verify core", err)
	if verified.Binary == "" {
		t.Fatal("verification did not name the core it ran")
	}
}

// The ceiling is the process's: a document past it ends the core, never the host.
func TestMemoryCeilingEndsOnlyTheCore(t *testing.T) {
	core, err := Binary()
	testutil.FailErr(t, "resolve core", err)
	var input bytes.Buffer
	for _, request := range []Request{
		{Action: "open", Handle: 1, Client: 1},
		{Action: "edit", Handle: 1, Edits: []Edit{{Insert: strings.Repeat("a", 6<<20)}}},
	} {
		raw, err := json.Marshal(request)
		testutil.FailErr(t, "encode request", err)
		testutil.FailErr(t, "frame request", writeFrame(&input, raw))
	}
	cmd := exec.CommandContext(t.Context(), core, "serve", "--memory-limit-bytes", strconv.Itoa(8<<20))
	cmd.Stdin = &input
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Success() {
		t.Fatalf("core past its ceiling = %v, want it to end abnormally", err)
	}
	if !strings.Contains(stderr.String(), "memory allocation") {
		t.Fatalf("core stderr = %q, want the refused allocation", stderr.String())
	}
}

func TestCoreRefusesMalformedFraming(t *testing.T) {
	core, err := Binary()
	testutil.FailErr(t, "resolve core", err)
	for name, tc := range map[string]struct {
		input  []byte
		reason string
	}{
		"oversized frame":   {binary.LittleEndian.AppendUint32(nil, maxRequestBytes+1), "exceeds the limit"},
		"truncated header":  {[]byte{1, 0}, "input ended inside a frame header"},
		"truncated payload": {append(binary.LittleEndian.AppendUint32(nil, 10), '{'), "failed to fill whole buffer"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.CommandContext(context.Background(), core, "serve", "--memory-limit-bytes", strconv.Itoa(memoryLimitBytes))
			cmd.Stdin = bytes.NewReader(tc.input)
			out, err := cmd.Output()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 2 {
				t.Fatalf("core on %s = %v, want protocol exit 2", name, err)
			}
			if !strings.Contains(string(exit.Stderr), tc.reason) {
				t.Fatalf("core on %s reported %q, want %q", name, exit.Stderr, tc.reason)
			}
			if hello, err := readFrame(bytes.NewReader(out)); err != nil || string(hello) != `{"protocol":1}` {
				t.Fatalf("core did not announce its protocol first: %q, %v", hello, err)
			}
		})
	}
}

func TestHostAndCoreDeclareOneProtocol(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("native", "src", "main.rs"))
	testutil.FailErr(t, "read core source", err)
	declared := regexp.MustCompile(`(?m)^const PROTOCOL: u32 = (\d+);$`).FindSubmatch(source)
	if declared == nil {
		t.Fatal("native/src/main.rs no longer declares const PROTOCOL")
	}
	if string(declared[1]) != strconv.Itoa(protocolVersion) {
		t.Fatalf("core declares protocol %s, host requires %d", declared[1], protocolVersion)
	}
}

func TestStalledCoreHelperProcess(t *testing.T) {
	if os.Getenv("PW_TEST_STALLED_DOCCORE") != "1" {
		return
	}
	if err := writeFrame(os.Stdout, []byte(`{"protocol":1}`)); err != nil {
		os.Exit(1)
	}
	// Stop reading stdin and stay alive until the parent terminates the process.
	select {}
}

func startStalledCoreProcess(t *testing.T) *process {
	t.Helper()
	exe, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)
	cmd := exec.CommandContext(context.Background(), exe, "-test.run=^TestStalledCoreHelperProcess$")
	cmd.Env = append(os.Environ(), "PW_TEST_STALLED_DOCCORE=1")
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "stdin pipe", err)
	stdout, err := cmd.StdoutPipe()
	testutil.FailErr(t, "stdout pipe", err)
	p := &process{
		cmd: cmd, stdin: stdin, stderr: &tail{limit: stderrTailBytes},
		frames: make(chan []byte, 1), done: make(chan struct{}), stopping: make(chan struct{}),
	}
	cmd.Stderr = p.stderr
	testutil.FailErr(t, "start stalled helper", cmd.Start())
	go p.read(stdout, func() {})
	testutil.FailErr(t, "handshake stalled helper", p.handshake(t.Context()))
	return p
}

func TestExchangeTimesOutWhenHelperStopsReadingLargeRequest(t *testing.T) {
	p := startStalledCoreProcess(t)
	engine := &Engine{proc: p}
	t.Cleanup(func() {
		p.stop(0)
	})

	large := bytes.Repeat([]byte("a"), 2<<20)
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := p.exchange(ctx, large)
		done <- err
	}()

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case err := <-done:
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("exchange with stalled reader = %v, want ErrTimeout", err)
		}
	case <-timer.C:
		p.stop(0)
		<-done
		t.Fatalf("exchange blocked in writeFrame past call timeout")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- engine.Close(t.Context())
	}()
	closeTimer := time.NewTimer(2 * time.Second)
	defer closeTimer.Stop()
	select {
	case err := <-closeDone:
		testutil.FailErr(t, "close engine after write timeout", err)
	case <-closeTimer.C:
		t.Fatalf("Close hung after stalled write timeout")
	}
}

func TestImmediateExitCoreHelperProcess(t *testing.T) {
	mode := os.Getenv("PW_TEST_DOCCORE_EXIT_MODE")
	if mode == "" {
		return
	}
	if err := writeFrame(os.Stdout, []byte(`{"protocol":1}`)); err != nil {
		os.Exit(1)
	}
	if _, err := readFrame(os.Stdin); err != nil {
		os.Exit(2)
	}
	if mode == "answer_then_exit" {
		if err := writeFrame(os.Stdout, []byte(`{"ok":true}`)); err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	}
	os.Exit(1)
}

func startImmediateExitCoreProcess(t *testing.T, mode string) *process {
	t.Helper()
	exe, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)
	cmd := exec.CommandContext(context.Background(), exe, "-test.run=^TestImmediateExitCoreHelperProcess$")
	cmd.Env = append(os.Environ(), "PW_TEST_DOCCORE_EXIT_MODE="+mode)
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "stdin pipe", err)
	stdout, err := cmd.StdoutPipe()
	testutil.FailErr(t, "stdout pipe", err)
	p := &process{
		cmd: cmd, stdin: stdin, stderr: &tail{limit: stderrTailBytes},
		frames: make(chan []byte, 1), done: make(chan struct{}), stopping: make(chan struct{}),
	}
	cmd.Stderr = p.stderr
	testutil.FailErr(t, "start immediate-exit helper", cmd.Start())
	go p.read(stdout, func() {})
	testutil.FailErr(t, "handshake immediate-exit helper", p.handshake(t.Context()))
	return p
}

type closeSignaledStdin struct {
	writeNum int
	onBody   func()
	closed   chan struct{}
	once     sync.Once
}

func (s *closeSignaledStdin) Write(p []byte) (int, error) {
	s.writeNum++
	if s.writeNum == 2 {
		s.onBody()
		<-s.closed
	}
	return len(p), nil
}

func (s *closeSignaledStdin) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

func TestExchangeReceivesFinalAnswerBeforeImmediateExit(t *testing.T) {
	t.Run("answer then exit delivers frame", func(t *testing.T) {
		p := startImmediateExitCoreProcess(t, "answer_then_exit")
		t.Cleanup(func() { p.stop(0) })
		resp, err := p.exchange(t.Context(), []byte(`{"op":"ping"}`))
		testutil.FailErr(t, "exchange with answer before exit", err)
		if string(resp) != `{"ok":true}` {
			t.Fatalf("resp = %q, want {\"ok\":true}", resp)
		}
	})
	t.Run("done racing with write drains buffered answer", func(t *testing.T) {
		var p *process
		stdin := &closeSignaledStdin{
			closed: make(chan struct{}),
			onBody: func() {
				p.frames <- []byte(`{"ok":true}`)
				close(p.done)
			},
		}
		p = &process{
			stdin:    stdin,
			frames:   make(chan []byte, 1),
			done:     make(chan struct{}),
			stopping: make(chan struct{}),
			exitErr:  ErrExited,
		}
		resp, err := p.exchange(t.Context(), []byte(`{"op":"ping"}`))
		testutil.FailErr(t, "exchange when done closes during write", err)
		if string(resp) != `{"ok":true}` {
			t.Fatalf("resp = %q, want {\"ok\":true}", resp)
		}
	})
	t.Run("receive drains buffered answer after done closes", func(t *testing.T) {
		for i := range 64 {
			p := &process{
				frames:  make(chan []byte, 1),
				done:    make(chan struct{}),
				exitErr: ErrExited,
			}
			p.frames <- []byte(`{"ok":true}`)
			close(p.done)
			resp, err := p.receive(t.Context())
			if err != nil || string(resp) != `{"ok":true}` {
				t.Fatalf("iter %d: receive after done = (%q, %v), want ({\"ok\":true}, nil)", i, resp, err)
			}
		}
	})
	t.Run("exit without answer returns error", func(t *testing.T) {
		p := startImmediateExitCoreProcess(t, "exit_without_answer")
		t.Cleanup(func() { p.stop(0) })
		if resp, err := p.exchange(t.Context(), []byte(`{"op":"ping"}`)); !errors.Is(err, ErrExited) {
			t.Fatalf("exchange with exit without answer = (%q, %v), want ErrExited", resp, err)
		}
	})
}
