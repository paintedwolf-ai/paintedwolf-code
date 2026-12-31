package nativegen

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/inference/driverenv"
	"github.com/lycaon/lycaon/internal/modelstore"
)

type processSpec struct {
	binary, directory, artifact, metallib, pci string
	attempt                                    *modelstore.MLXRuntimeAttempt
}

type rpcProcess struct {
	cmd          *exec.Cmd
	cleanup      func()
	attempt      *modelstore.MLXRuntimeAttempt
	input        io.WriteCloser
	output       io.ReadCloser
	outputOnce   sync.Once
	done         chan struct{}
	device       *inference.Device
	owner        string
	generation   uint64
	sequence     uint64
	callMu       sync.Mutex
	mu           sync.Mutex
	exited       bool
	canceled     bool
	gpuStarted   bool
	phase        string
	exitErr      error
	lease        *modelstore.Lease
	reservations []*inference.Reservation
	beforeLoad   func() error
	beforeGrowth func(memoryObservation) error
	memory       memoryObservation
}

func startProcess(ctx context.Context, spec processSpec, lease *modelstore.Lease, device *inference.Device, owner string, generation uint64) (*rpcProcess, error) {
	args := []string{"--model", spec.directory, "--artifact-id", spec.artifact}
	if spec.metallib != "" {
		args = append(args, "--metallib", spec.metallib)
	}
	if spec.pci != "" {
		args = append(args, "--device-pci", spec.pci)
	}
	environment, driverCleanup, err := driverenv.Prepare(configlayout.EngineRoot())
	if err != nil {
		lease.Release()
		return nil, err
	}
	cmd, commandCleanup, err := execpkg.PrepareCommand(context.WithoutCancel(ctx), spec.binary, args, execpkg.ExecOpts{Launch: execpkg.HostLaunch("generation_engine"), NoTimeout: true, AppendEnv: environment})
	if err != nil {
		driverCleanup()
		lease.Release()
		return nil, err
	}
	cleanup := func() { commandCleanup(); driverCleanup() }
	cmd.WaitDelay = 2 * time.Second
	cmd.Stderr = io.Discard
	input, err := cmd.StdinPipe()
	if err != nil {
		cleanup()
		lease.Release()
		return nil, err
	}
	outputRead, outputWrite, err := os.Pipe()
	if err != nil {
		cleanup()
		err = errors.Join(err, input.Close())
		lease.Release()
		return nil, err
	}
	cmd.Stdout = outputWrite
	if err = execpkg.StartPrepared(ctx, cmd); err != nil {
		cleanup()
		err = errors.Join(err, input.Close(), outputRead.Close(), outputWrite.Close())
		lease.Release()
		return nil, err
	}
	_ = outputWrite.Close()
	output := &engineOutput{file: outputRead}
	child := &rpcProcess{cleanup: cleanup, attempt: spec.attempt, cmd: cmd, input: input, output: output, done: make(chan struct{}), device: device, owner: owner, generation: generation, lease: lease}
	go child.reap(output)
	return child, nil
}

func (p *rpcProcess) retain(reservations ...*inference.Reservation) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exited {
		for _, reservation := range reservations {
			reservation.Release()
		}
		return errors.New("native generation: process exited before reservation")
	}
	p.reservations = append(p.reservations, reservations...)
	return nil
}

func (p *rpcProcess) kill()        { _ = p.cmd.Process.Kill() }
func (p *rpcProcess) close()       { p.kill(); <-p.done }
func (p *rpcProcess) closeOutput() { p.outputOnce.Do(func() { _ = p.output.Close() }) }

// The total shutdown bound includes waiting for other work on the device.
// Once admitted, a stalled native shutdown still gets only two seconds.
const modelShutdownTimeout = 10 * time.Second
const nativeShutdownTimeout = 2 * time.Second

func (p *rpcProcess) shutdown(ctx context.Context) error {
	err := p.call(ctx, command{Method: "shutdown"}, "shutdown", inference.Foreground, true, nil)
	if err != nil {
		p.close()
	}
	return err
}

func (p *rpcProcess) settleShutdown(ctx context.Context, err error) error {
	if err == nil {
		select {
		case <-p.done:
			return nil
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	p.close()
	return err
}

// call settles device work before returning a permit to the shared queue.
func (p *rpcProcess) call(ctx context.Context, request command, kind string, priority inference.Priority, compute bool, target any) (callErr error) {
	// The native side discarded its failed allocation under this permit.
	// Request normal shutdown after the RPC lock and permit are released.
	defer func() {
		var service *ServiceError
		if request.Method != "shutdown" && errors.As(callErr, &service) && service.Code == "allocation" {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), modelShutdownTimeout)
			defer cancel()
			if err := p.shutdown(cleanup); err != nil {
				callErr = errors.Join(callErr, err)
				return
			}
			callErr = &liveLoadError{phase: request.Method, reason: service.Message}
		}
	}()
	p.callMu.Lock()
	defer p.callMu.Unlock()
	defer func() {
		select {
		case <-p.done:
			p.closeOutput()
		default:
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-p.done:
		return p.exitFailure()
	default:
	}
	if compute {
		if p.device == nil {
			return errors.New("native generation: device admission is unavailable")
		}
		permit, err := p.device.Acquire(ctx, inference.Work{Owner: p.owner, Generation: p.generation, Priority: priority, Step: request.Method})
		if err != nil {
			if request.Method == "shutdown" {
				p.retireIdleBeforeDispatch()
			}
			return err
		}
		defer permit.Complete()
	}
	if request.Method == "load" && p.beforeLoad != nil {
		if err := p.beforeLoad(); err != nil {
			return err
		}
	}
	if p.beforeGrowth != nil && mayGrowKV(request.Method, target) {
		if err := p.beforeGrowth(p.memory); err != nil {
			return atMemoryPhase(err, request.Method, 0)
		}
	}
	timeout := 2 * time.Minute
	if request.Method == "shutdown" {
		timeout = nativeShutdownTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	p.sequence++
	payload, err := json.Marshal(struct {
		Version uint32  `json:"version"`
		ID      uint64  `json:"id"`
		Command command `json:"command"`
	}{protocolVersion, p.sequence, request})
	if err != nil {
		return err
	}
	step := request.Method == "advance" || request.Method == "advance_preparation" || request.Method == "prepare" || request.Method == "measure"
	p.notePhase(request.Method, target)
	stop := p.watchCancellation(ctx, step)
	defer stop()
	if err = writeProtocolFrame(p.input, payload); err != nil {
		p.close()
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), p.exitErr)
		}
		return errors.Join(err, p.exitErr)
	}
	reply, err := readProtocolFrame(p.output)
	if err != nil {
		p.close()
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), p.exitErr)
		}
		return errors.Join(err, p.exitErr)
	}
	if stop() {
		p.close()
		return errors.Join(ctx.Err(), p.exitErr)
	}
	result, err := readResponse(reply, p.sequence, kind, &p.memory)
	if err == nil {
		if target == nil {
			target = &struct {
				Kind string `json:"kind"`
			}{}
		}
		err = decodeStrict(result, target)
		if checked, ok := target.(interface{ validate() error }); err == nil && ok {
			err = checked.validate()
		}
	}
	if err == nil {
		p.settledPhase(request.Method, target)
	}
	if request.Method == "shutdown" {
		return p.settleShutdown(ctx, err)
	}
	if err != nil {
		var service *ServiceError
		if !errors.As(err, &service) || service.Code == "device" || service.Code == "artifact" {
			p.close()
		}
	}
	if ctx.Err() != nil {
		if !step {
			p.cancelKill(ctx.Err())
			<-p.done
		}
		return ctx.Err()
	}
	return err
}
