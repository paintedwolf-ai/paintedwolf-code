package nativegen

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMain(m *testing.M) {
	if address := os.Getenv("PW_NATIVEGEN_OUTPUT_HOLDER"); address != "" {
		holdOutput(address)
		os.Exit(0)
	}
	if os.Getenv("PW_NATIVEGEN_PROCESS_FIXTURE") == "3" {
		inventoryFixture()
		os.Exit(0)
	}
	if os.Getenv("PW_NATIVEGEN_PROCESS_FIXTURE") == "2" {
		runtimeFixture()
		os.Exit(0)
	}
	if os.Getenv("PW_NATIVEGEN_PROCESS_FIXTURE") == "1" {
		processFixture()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func processFixture() {
	for {
		payload, err := readProtocolFrame(os.Stdin)
		if err != nil {
			return
		}
		var request struct {
			Version uint32  `json:"version"`
			ID      uint64  `json:"id"`
			Command command `json:"command"`
		}
		if json.Unmarshal(payload, &request) != nil {
			os.Exit(2)
		}
		reply := map[string]any{"status": "ok", "id": request.ID, "result": map[string]any{"kind": "cleared"}}
		switch request.Command.Method {
		case "hang", "advance":
			if request.Command.Method == "advance" && os.Getenv("PW_NATIVEGEN_STEP_HANG") != "1" {
				break
			}
			// Reading another frame keeps the process alive without replying.
			_, _ = readProtocolFrame(os.Stdin)
			return
		case "exit_held", "reply_exit_held":
			holder := exec.Command(os.Args[0])
			holder.Env = append(os.Environ(), "PW_NATIVEGEN_OUTPUT_HOLDER="+os.Getenv("PW_NATIVEGEN_HOLDER_ADDRESS"))
			holder.Stdout = os.Stdout
			if holder.Start() != nil {
				os.Exit(2)
			}
			if request.Command.Method == "exit_held" {
				return
			}
		case "invalid":
			reply["result"] = map[string]any{"kind": "cleared", "unexpected": true}
		case "allocation":
			delete(reply, "result")
			reply["status"], reply["code"], reply["message"] = "error", "allocation", "Metal could not allocate 16384 bytes"
		case "capacity":
			delete(reply, "result")
			reply["status"], reply["code"], reply["message"] = "error", "capacity", "fixture capacity"
		case "shutdown":
			reply["result"] = map[string]any{"kind": "shutdown"}
			if os.Getenv("PW_NATIVEGEN_SHUTDOWN_FIXTURE") == "reject" {
				delete(reply, "result")
				reply["status"], reply["code"], reply["message"] = "error", "capacity", "fixture shutdown rejected"
			}
		}
		payload, err = json.Marshal(reply)
		if err != nil || writeProtocolFrame(os.Stdout, payload) != nil {
			return
		}
		if request.Command.Method == "reply_exit_held" {
			return
		}
		if request.Command.Method == "shutdown" && os.Getenv("PW_NATIVEGEN_SHUTDOWN_FIXTURE") == "" {
			return
		}
	}
}

func fixtureProcess(t *testing.T) (*rpcProcess, *inference.Device, *inference.MemoryBudget) {
	t.Helper()
	t.Setenv("PW_NATIVEGEN_PROCESS_FIXTURE", "1")
	binary, err := os.Executable()
	if err != nil {
		testutil.FailErr(t, "locate fixture executable", err)
	}
	device, _ := inference.NewDevice(4)
	budget, _ := inference.NewMemoryBudget(100)
	reservation, _ := budget.Reserve(100)
	child, err := startProcess(t.Context(), processSpec{binary: binary, directory: t.TempDir(), artifact: "fixture"}, nil, device, "fixture", 1)
	if err != nil {
		reservation.Release()
		testutil.FailErr(t, "start fixture process", err)
	}
	t.Cleanup(child.close)
	if err := child.retain(reservation); err != nil {
		testutil.FailErr(t, "retain memory reservation", err)
	}
	return child, device, budget
}

func TestProcessRetainsMemoryAcrossRecoverableErrors(t *testing.T) {
	child, device, budget := fixtureProcess(t)
	err := child.call(context.Background(), command{Method: "capacity"}, "cleared", inference.Foreground, true, nil)
	var service *ServiceError
	if !errors.As(err, &service) || service.Code != "capacity" {
		t.Fatalf("capacity response = %v", err)
	}
	if budget.Snapshot().ReservedBytes != 100 || device.Snapshot().Active != nil {
		t.Fatal("recoverable failure released memory or retained a completed step")
	}
	if err := child.call(context.Background(), command{Method: "clear_prefix"}, "cleared", inference.Foreground, true, nil); err != nil {
		testutil.FailErr(t, "clear prefix", err)
	}
	child.close()
	if budget.Snapshot().ReservedBytes != 0 {
		t.Fatal("reaped process retained its reservation")
	}
}

func TestProcessMalformedResultReapsBeforeReleasingAdmission(t *testing.T) {
	child, device, budget := fixtureProcess(t)
	if err := child.call(context.Background(), command{Method: "invalid"}, "cleared", inference.Foreground, true, nil); err == nil {
		t.Fatal("accepted an undeclared result field")
	}
	select {
	case <-child.done:
	default:
		t.Fatal("call returned before reaping the failed process")
	}
	if device.Snapshot().Active != nil || budget.Snapshot().ReservedBytes != 0 {
		t.Fatal("reaped process retained admission")
	}
}

func TestMLXUnloadShutsDownAndReapsProcess(t *testing.T) {
	child, device, budget := fixtureProcess(t)
	// A decision already running on the shared device must be allowed to settle
	// before the MLX runner can synchronize and free its buffers.
	permit, err := device.Acquire(t.Context(), inference.Work{Owner: "decision", Generation: 1, Step: "predict", Priority: inference.Foreground})
	testutil.FailErr(t, "hold device for decision", err)
	defer permit.Complete()
	timer := time.AfterFunc(2500*time.Millisecond, permit.Complete)
	defer timer.Stop()
	runtime := Runtime{config: RuntimeConfig{Backend: "mlx"}, loaded: &loadedProcess{process: child}}
	runtime.unload(t.Context())
	if runtime.loaded != nil || !child.cmd.ProcessState.Success() {
		t.Fatalf("unload did not allow the fixture to exit after shutdown: %v", child.cmd.ProcessState)
	}
	if device.Snapshot().Active != nil || budget.Snapshot().ReservedBytes != 0 {
		t.Fatal("unload retained admission")
	}
}

func TestProcessShutdownKillsAfterRejectionOrStalledExit(t *testing.T) {
	for _, mode := range []string{"reject", "stall"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("PW_NATIVEGEN_SHUTDOWN_FIXTURE", mode)
			child, device, budget := fixtureProcess(t)
			input := &notifyingInput{WriteCloser: child.input, wrote: make(chan struct{})}
			child.input = input
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			child.shutdown(ctx)
			select {
			case <-input.wrote:
			default:
				t.Fatal("shutdown never sent the command")
			}
			if child.cmd.ProcessState.ExitCode() != -1 || device.Snapshot().Active != nil || budget.Snapshot().ReservedBytes != 0 {
				t.Fatalf("shutdown did not kill and reap process: %v", child.cmd.ProcessState)
			}
		})
	}
}

type notifyingInput struct {
	io.WriteCloser
	wrote chan struct{}
	once  sync.Once
}

func (w *notifyingInput) Write(p []byte) (int, error) {
	n, err := w.WriteCloser.Write(p)
	w.once.Do(func() { close(w.wrote) })
	return n, err
}

func TestProcessCancellationReapsBeforeReturning(t *testing.T) {
	for _, method := range []string{"hang", "advance"} {
		t.Run(method, func(t *testing.T) {
			t.Setenv("PW_NATIVEGEN_STEP_HANG", "1")
			assertCanceledProcessReaped(t, method)
		})
	}
}

func assertCanceledProcessReaped(t *testing.T, method string) {
	t.Helper()
	child, device, budget := fixtureProcess(t)
	input := &notifyingInput{WriteCloser: child.input, wrote: make(chan struct{})}
	child.input = input
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- child.call(ctx, command{Method: method}, "cleared", inference.Foreground, true, nil)
	}()
	<-input.wrote
	if device.Snapshot().Active == nil || budget.Snapshot().ReservedBytes != 100 {
		t.Fatal("physical work started without admission")
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled call = %v", err)
	}
	select {
	case <-child.done:
	default:
		t.Fatal("cancellation returned before process reap")
	}
	if device.Snapshot().Active != nil || budget.Snapshot().ReservedBytes != 0 {
		t.Fatal("cancellation retained admission")
	}
}

func TestMetalAllocationFailureReapsCleanlyAndReleasesReservations(t *testing.T) {
	child, device, budget := fixtureProcess(t)
	err := child.call(t.Context(), command{Method: "allocation"}, "loaded", inference.Foreground, true, nil)
	assertAllocationShutdownOutcome(t, child, device, budget, err)
}

type readAfterExit struct {
	io.ReadCloser
	child *rpcProcess
	once  sync.Once
}

func (r *readAfterExit) Read(p []byte) (int, error) {
	r.child.mu.Lock()
	isShutdown := r.child.phase == "shutdown"
	r.child.mu.Unlock()
	if isShutdown {
		r.once.Do(func() { <-r.child.done })
	}
	return r.ReadCloser.Read(p)
}

func TestMetalAllocationFailureReadsShutdownReplyAfterChildExit(t *testing.T) {
	child, device, budget := fixtureProcess(t)
	child.output = &readAfterExit{ReadCloser: child.output, child: child}

	err := child.call(t.Context(), command{Method: "allocation"}, "loaded", inference.Foreground, true, nil)
	assertAllocationShutdownOutcome(t, child, device, budget, err)
}

func assertAllocationShutdownOutcome(t *testing.T, child *rpcProcess, device *inference.Device, budget *inference.MemoryBudget, err error) {
	t.Helper()
	var blocked *liveLoadError
	if !errors.As(err, &blocked) || blocked.phase != "allocation" {
		t.Fatalf("allocation failure error = %v, want *liveLoadError(phase=allocation)", err)
	}
	if child.cmd.ProcessState == nil || !child.cmd.ProcessState.Success() {
		t.Fatalf("allocation shutdown child exit = %v, want exit status 0", child.cmd.ProcessState)
	}
	if snap := budget.Snapshot(); snap.ReservedBytes != 0 {
		t.Fatalf("allocation shutdown retained reservation: %+v", snap)
	}
	if active := device.Snapshot().Active; active != nil {
		t.Fatalf("allocation shutdown retained active device work: %+v", active)
	}
}

// holdOutput keeps the inherited standard output open until the test hangs up.
func holdOutput(address string) {
	conn, err := net.Dial("tcp", address)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, conn)
	_ = conn.Close()
}

func TestCallEndsWithTheEngineWhileAnotherProcessHoldsItsOutput(t *testing.T) {
	for _, test := range []struct {
		method  string
		replied bool
	}{{"exit_held", false}, {"reply_exit_held", true}} {
		t.Run(test.method, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			testutil.FailErr(t, "listen for output holder", err)
			t.Setenv("PW_NATIVEGEN_HOLDER_ADDRESS", listener.Addr().String())
			child, device, budget := fixtureProcess(t)
			if test.replied {
				child.output = &readAfterDone{ReadCloser: child.output, done: child.done}
			}

			result := make(chan error, 1)
			go func() {
				result <- child.call(context.Background(), command{Method: test.method}, "cleared", inference.Foreground, true, nil)
			}()
			holder, err := listener.Accept()
			testutil.FailErr(t, "accept output holder", err)
			t.Cleanup(func() {
				_ = holder.(*net.TCPConn).CloseWrite()
				_, _ = io.Copy(io.Discard, holder)
				_ = holder.Close()
				_ = listener.Close()
			})
			select {
			case err = <-result:
			case <-time.After(30 * time.Second):
				t.Fatal("call still waits for output after the engine ended")
			}
			if test.replied {
				testutil.FailErr(t, "read the reply written before the exit", err)
			} else if !errors.Is(err, io.EOF) {
				t.Fatalf("call after a silent exit = %v, want end of output", err)
			}
			if device.Snapshot().Active != nil || budget.Snapshot().ReservedBytes != 0 {
				t.Fatal("ended engine retained device work or memory")
			}
		})
	}
}

type readAfterDone struct {
	io.ReadCloser
	done <-chan struct{}
}

func (r *readAfterDone) Read(p []byte) (int, error) {
	<-r.done
	return r.ReadCloser.Read(p)
}
