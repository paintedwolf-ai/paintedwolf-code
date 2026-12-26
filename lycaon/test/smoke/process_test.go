package smoke_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/startupprotocol"
	"github.com/lycaon/lycaon/internal/testutil"
)

type smokeProcess struct {
	done      chan struct{}
	err       error
	ready     chan smokeReadyResult
	stdoutEOF chan struct{}
}

type smokeReadyResult struct {
	port int
	err  error
}

func startSmokeProcess(t *testing.T, proc *exec.Cmd) *smokeProcess {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sidecar.log")
	log, err := os.Create(path)
	testutil.FailErr(t, "create sidecar log", err)
	proc.Stdout, proc.Stderr = log, log
	t.Cleanup(func() {
		testutil.FailErr(t, "close sidecar log", log.Close())
		if t.Failed() {
			data, err := os.ReadFile(path)
			testutil.FailErr(t, "read sidecar log", err)
			t.Logf("sidecar output:\n%s", data)
		}
	})
	testutil.FailErr(t, "start sidecar", proc.Start())
	child := &smokeProcess{done: make(chan struct{})}
	go func() {
		child.err = proc.Wait()
		close(child.done)
	}()
	t.Cleanup(func() {
		_ = proc.Process.Kill()
		<-child.done
	})
	return child
}

// startSmokeEngine starts the real engine bound to 127.0.0.1:0 with the
// structured startup protocol enabled so the OS assigns an ephemeral port
// without a probe-and-rebind race. Call waitForReady after any stdin handoff.
func startSmokeEngine(t *testing.T, proc *exec.Cmd) *smokeProcess {
	t.Helper()
	env := proc.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	env = withoutEnv(withoutEnv(env, "LYCAON_ADDR"), startupprotocol.ProtocolEnv)
	env = append(env, "LYCAON_ADDR=127.0.0.1:0", startupprotocol.ProtocolEnv+"=1")
	proc.Env = env

	path := filepath.Join(t.TempDir(), "sidecar.log")
	log, err := os.Create(path)
	testutil.FailErr(t, "create sidecar log", err)
	proc.Stderr = log
	stdout, err := proc.StdoutPipe()
	testutil.FailErr(t, "open sidecar startup protocol pipe", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "close sidecar log", log.Close())
		if t.Failed() {
			data, err := os.ReadFile(path)
			testutil.FailErr(t, "read sidecar log", err)
			t.Logf("sidecar output:\n%s", data)
		}
	})
	testutil.FailErr(t, "start sidecar", proc.Start())
	child := &smokeProcess{
		done:      make(chan struct{}),
		ready:     make(chan smokeReadyResult, 1),
		stdoutEOF: make(chan struct{}),
	}
	go func() {
		defer close(child.stdoutEOF)
		port, readErr := readStartupReadyPort(stdout)
		child.ready <- smokeReadyResult{port: port, err: readErr}
		_, _ = io.Copy(io.Discard, stdout)
	}()
	go func() {
		<-child.stdoutEOF
		child.err = proc.Wait()
		close(child.done)
	}()
	t.Cleanup(func() {
		_ = proc.Process.Kill()
		<-child.done
	})
	return child
}

func (p *smokeProcess) waitForReady(t *testing.T) string {
	t.Helper()
	var res smokeReadyResult
	select {
	case res = <-p.ready:
	case <-p.done:
		t.Fatalf("sidecar exited before ready: %v", p.err)
	case <-t.Context().Done():
		t.Fatalf("timed out waiting for sidecar ready: %v", t.Context().Err())
	}
	if res.err != nil {
		select {
		case <-p.done:
			t.Fatalf("sidecar exited before ready: %v (%v)", p.err, res.err)
		default:
		}
		t.Fatalf("read sidecar ready port: %v", res.err)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", res.port)
	p.waitForHealth(t, baseURL)
	return baseURL
}

func readStartupReadyPort(r io.Reader) (int, error) {
	dec := json.NewDecoder(r)
	for {
		var record struct {
			Kind  string `json:"kind"`
			Phase string `json:"phase"`
			Port  int    `json:"port"`
			Code  string `json:"code"`
		}
		if err := dec.Decode(&record); err != nil {
			if errors.Is(err, io.EOF) {
				return 0, io.ErrUnexpectedEOF
			}
			return 0, fmt.Errorf("decode startup protocol: %w", err)
		}
		switch record.Kind {
		case "ready":
			if record.Port <= 0 || record.Port > 65535 {
				return 0, fmt.Errorf("startup ready port %d is invalid", record.Port)
			}
			return record.Port, nil
		case "failed":
			return 0, fmt.Errorf("startup failed at phase %q: %s", record.Phase, record.Code)
		}
	}
}

func (p *smokeProcess) waitForHealth(t *testing.T, baseURL string) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	testutil.WaitFor(t, "the sidecar reports healthy", func() bool {
		select {
		case <-p.done:
			t.Fatalf("sidecar exited before health: %v", p.err)
		default:
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/health", nil)
		testutil.FailErr(t, "health request", err)
		resp, err := client.Do(req)
		if resp != nil {
			defer resp.Body.Close()
		}
		return err == nil && resp.StatusCode == http.StatusOK
	})

}

func TestSmokeStartupFailureReportsExitAndOutput(t *testing.T) {
	const mode = "PW_SMOKE_STARTUP_FIXTURE"
	switch os.Getenv(mode) {
	case "engine":
		fmt.Fprintln(os.Stderr, "fixture startup rejected")
		os.Exit(7)
	case "probe":
		proc := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSmokeStartupFailureReportsExitAndOutput$", "-test.short=true")
		proc.Env = append(os.Environ(), mode+"=engine")
		startSmokeProcess(t, proc).waitForHealth(t, "http://127.0.0.1:0")
		return
	}
	ctx := t.Context()
	probe := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSmokeStartupFailureReportsExitAndOutput$", "-test.short=true")
	probe.Env = append(os.Environ(), mode+"=probe")
	output, err := probe.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("startup failure did not finish cleanup: %v\n%s", ctx.Err(), output)
	}
	if err == nil || !strings.Contains(string(output), "sidecar exited before health: exit status 7") ||
		!strings.Contains(string(output), "fixture startup rejected") {
		t.Fatalf("startup failure lost its exit or output: err=%v\n%s", err, output)
	}
}
