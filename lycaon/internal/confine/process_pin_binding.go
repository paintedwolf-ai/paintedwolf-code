package confine

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/lycaon/lycaon/internal/helperprocess"
)

const (
	pinCwdFDFlag         = "--launch-cwd-fd"
	pinReadyFDFlag       = "--launch-ready-fd"
	pinReleaseFDFlag     = "--launch-release-fd"
	pinExecutableFDFlag  = "--launch-entry-fd"
	pinEntryFlag         = "--launch-entry"
	pinHostExecutionFlag = "--launch-host-execution"
	pinFinalFlag         = "--launch-final"
)

type processHandoff struct {
	ctx                                              context.Context
	inputs                                           *ProcessInputs
	readyRead, readyWrite, releaseRead, releaseWrite *os.File
	environment, helperArguments                     []string
	helperPath, command                              string
	files                                            []*os.File
	check                                            func(context.Context) error
}

var processHandoffs sync.Map

// BindProcessInputs installs the same native-path handoff for every prepared
// LaunchPlan. The authority callback is the initiating owner's current check.
func BindProcessInputs(ctx context.Context, cmd *exec.Cmd, inputs *ProcessInputs, nativePath, name string, args, environment []string, check func(context.Context) error) (func(), error) {
	if inputs == nil || check == nil {
		return nil, fmt.Errorf("launch requires captured inputs and current authority")
	}
	if err := inputs.limits.checkCommand(name, args, environment); err != nil {
		return nil, err
	}
	if err := inputs.revalidate(ctx); err != nil {
		return nil, err
	}
	maximum, err := nativeArgumentBudget()
	if err != nil {
		return nil, err
	}
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	releaseRead, releaseWrite, err := os.Pipe()
	if err != nil {
		_ = readyRead.Close()
		_ = readyWrite.Close()
		return nil, err
	}
	state := &processHandoff{ctx: ctx, command: name, inputs: inputs, readyRead: readyRead, readyWrite: readyWrite, releaseRead: releaseRead, releaseWrite: releaseWrite, check: check}
	var hostProfileRead *os.File
	closeState := func() {
		if hostProfileRead != nil {
			_ = hostProfileRead.Close()
		}
		_ = readyRead.Close()
		_ = readyWrite.Close()
		_ = releaseRead.Close()
		_ = releaseWrite.Close()
	}
	if !IsHelperInvocation(cmd.Args) {
		self, err := os.Executable()
		if err != nil {
			closeState()
			return nil, err
		}
		pr, pw, err := os.Pipe()
		if err != nil {
			closeState()
			return nil, err
		}
		_ = pw.Close()
		hostProfileRead = pr
		cmd.Path = self
		cmd.Err = nil
		cmd.Args = append([]string{self, helperFlag, profileFDFlag, strconv.Itoa(helperProfileFD), pinHostExecutionFlag, "--", name}, args...)
		cmd.ExtraFiles = append([]*os.File{pr}, cmd.ExtraFiles...)
	}
	inputs.mu.Lock()
	if inputs.closed || inputs.bound {
		inputs.mu.Unlock()
		closeState()
		return nil, ErrLaunchIdentityChanged
	}
	inputs.bound = true
	environment = helperprocess.Environment(environment)
	first := 3 + len(cmd.ExtraFiles)
	cmd.ExtraFiles = append(cmd.ExtraFiles, inputs.cwd, readyWrite, releaseRead, inputs.entry.file)
	entry := strings.Clone(nativePath)
	inputs.mu.Unlock()
	split := slices.Index(cmd.Args, "--")
	if split < 0 {
		closeState()
		return nil, fmt.Errorf("native helper target boundary absent")
	}
	flags := []string{pinCwdFDFlag, strconv.Itoa(first), pinReadyFDFlag, strconv.Itoa(first + 1), pinReleaseFDFlag, strconv.Itoa(first + 2), pinExecutableFDFlag, strconv.Itoa(first + 3), pinEntryFlag, entry}
	cmd.Args = append(append(append([]string(nil), cmd.Args[:split]...), flags...), cmd.Args[split:]...)
	cmd.Env = cloneVector(environment)
	state.environment = cloneVector(environment)
	state.helperArguments = cloneVector(cmd.Args)
	state.helperPath = cmd.Path
	state.files = append([]*os.File(nil), cmd.ExtraFiles...)
	cmd.Dir = ""
	// The helper envelope and the eventual native invocation each obey the actual
	// combined native argv/environment allowance; neither ceiling is an OS promise.
	for _, vector := range [][]string{append([]string{name}, args...), cmd.Args} {
		var bytes int64
		for _, group := range [][]string{vector, environment} {
			for _, word := range group {
				bytes += int64(len(word)) + 1
			}
		}
		bytes += int64(len(vector)+len(environment)+2) * int64(unsafe.Sizeof(uintptr(0)))
		if bytes > int64(maximum) {
			closeState()
			return nil, &PlatformLaunchLimitError{int64(maximum), bytes}
		}
	}
	processHandoffs.Store(cmd, state)
	return func() { processHandoffs.Delete(cmd); closeState() }, nil
}

func cloneVector(vector []string) []string {
	out := make([]string, len(vector))
	for i, value := range vector {
		out[i] = strings.Clone(value)
	}
	return out
}

// ValidateProcessInputs runs before starting a prepared command, including after
// the existing Linux supervisor adds its own prefix. Caller I/O setup is allowed;
// changing the captured executable vector/environment/cwd is not.
func ValidateProcessInputs(ctx context.Context, cmd *exec.Cmd) error {
	value, ok := processHandoffs.Load(cmd)
	if !ok {
		return fmt.Errorf("command lacks prepared launch inputs")
	}
	state := value.(*processHandoff)
	if err := state.ctx.Err(); err != nil {
		return err
	}
	count := len(state.helperArguments)
	if cmd.Path != state.helperPath || len(cmd.ExtraFiles) < len(state.files) || !slices.Equal(cmd.ExtraFiles[:len(state.files)], state.files) || len(cmd.Args) < count || !slices.Equal(cmd.Args[len(cmd.Args)-count:], state.helperArguments) || !slices.Equal(cmd.Env, state.environment) || cmd.Dir != "" {
		return ErrLaunchIdentityChanged
	}
	if err := state.check(ctx); err != nil {
		return err
	}
	return state.inputs.revalidate(ctx)
}

// ConfirmProcessLaunch is called only after the existing owner registered the
// actual process/tree. It releases immutable inputs once; failure stays with that
// owner's native kill/reap and terminal settlement rather than replaying a launch.
func ConfirmProcessLaunch(ctx context.Context, cmd *exec.Cmd) error {
	return ConfirmProcessLaunchWithDelivery(ctx, cmd, nil)
}

// ProcessDelivery settles a prepared use after the helper has been released.
type ProcessDelivery interface {
	Commit(context.Context)
	Unconfirmed()
}

// ConfirmProcessLaunchWithDelivery prepares a delivery immediately before releasing
// the native helper and acknowledges it only after the target exec succeeds.
func ConfirmProcessLaunchWithDelivery(ctx context.Context, cmd *exec.Cmd, prepare func(context.Context) (ProcessDelivery, error)) error {
	value, ok := processHandoffs.Load(cmd)
	if !ok {
		return fmt.Errorf("prepared launch handoff is absent")
	}
	state := value.(*processHandoff)
	if err := state.ctx.Err(); err != nil {
		return err
	}
	// No time limit: a helper that dies closes its pipe, a stop cancels ctx, and a
	// busy machine can keep a healthy helper waiting for any length of time.
	ctx, cancel := context.WithCancel(ctx)
	//nolint:contextcheck // Links the handoff lifetime to the parent launch context.
	stop := context.AfterFunc(state.ctx, cancel)
	defer stop()
	defer cancel()
	_ = state.readyWrite.Close()
	_ = state.releaseRead.Close()
	ready, err := state.readReady(ctx)
	if err != nil {
		return fmt.Errorf("native helper readiness: %w", err)
	}
	if ready[0] == launchExecFailed {
		rest, err := readLaunchRecord(ctx, state.readyRead, 16)
		if err != nil {
			return fmt.Errorf("native helper readiness: %w", err)
		}
		return launchExecFailure(state.command, append(ready, rest...))
	}
	if ready[0] != launchReady && ready[0] != launchStartFolderUnavailable {
		return fmt.Errorf("native helper did not reach launch handoff")
	}
	if err := state.check(ctx); err != nil {
		return err
	}
	if err := state.inputs.revalidate(ctx); err != nil {
		return err
	}
	if ready[0] == launchStartFolderUnavailable {
		return &StartFolderError{}
	}
	var delivery ProcessDelivery
	if prepare != nil {
		delivery, err = prepare(ctx)
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if n, err := state.releaseWrite.Write([]byte{1}); err != nil {
		if n > 0 && delivery != nil {
			delivery.Unconfirmed()
		}
		return err
	}
	_ = state.releaseWrite.Close()
	record, err := readLaunchRecord(ctx, state.readyRead, 16)
	if err != nil {
		if delivery != nil {
			delivery.Unconfirmed()
		}
		return fmt.Errorf("native exec acknowledgment: %w", err)
	}
	if len(record) != 0 {
		if delivery != nil && !launchExecRecord(record) {
			delivery.Unconfirmed()
		}
		return launchExecFailure(state.command, record)
	}
	if delivery != nil {
		delivery.Commit(ctx)
	}
	return nil // CLOEXEC only, never a claim of completed output or effects.
}

// The first byte of what a helper reports to the host over the ready pipe.
const (
	launchReady                  = 1
	launchExecFailed             = 2 // an errno follows
	launchStartFolderUnavailable = 3
	launchHelpers                = 4 // a count and as many process IDs follow
	launchExecReturned           = 5 // errno from exec itself, after release
)

// launchHelpersRecord names the sandbox's own processes to the host.
func launchHelpersRecord(pids []int) []byte {
	record := []byte{launchHelpers, byte(len(pids))} // #nosec G115 -- the sandbox runs two
	for _, pid := range pids {
		record = binary.LittleEndian.AppendUint32(record, uint32(pid)) // #nosec G115 -- a live PID
	}
	return record
}

// readReady returns the byte that says how far the helper came. A sandboxed
// launch first names its own processes, which the lineage keeps.
func (h *processHandoff) readReady(ctx context.Context) ([]byte, error) {
	ready, err := readLaunchPart(ctx, h.readyRead, 1)
	if err != nil || ready[0] != launchHelpers {
		return ready, err
	}
	count, err := readLaunchPart(ctx, h.readyRead, 1)
	if err != nil {
		return nil, err
	}
	raw, err := readLaunchPart(ctx, h.readyRead, 4*int(count[0]))
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, count[0])
	for pid := range slices.Chunk(raw, 4) {
		pids = append(pids, int(binary.LittleEndian.Uint32(pid)))
	}
	h.inputs.lineage.RecordHelpers(pids)
	return readLaunchPart(ctx, h.readyRead, 1)
}

func launchExecRecord(record []byte) bool {
	return len(record) == 5 && (record[0] == launchExecFailed || record[0] == launchExecReturned)
}

func launchExecFailure(name string, record []byte) error {
	if !launchExecRecord(record) {
		return fmt.Errorf("invalid native exec handoff record")
	}
	errno := syscall.Errno(binary.LittleEndian.Uint32(record[1:]))
	if record[0] == launchExecReturned {
		return ClassifyExecError(name, errno)
	}
	return fmt.Errorf("native exec: %w", errno)
}

// readLaunchPart reads exactly size bytes while the helper keeps the pipe open.
func readLaunchPart(ctx context.Context, file *os.File, size int) ([]byte, error) {
	return awaitLaunchRead(ctx, file, func() ([]byte, error) {
		part := make([]byte, size)
		_, err := io.ReadFull(file, part)
		return part, err
	})
}

// readLaunchRecord reads what the helper wrote until it closed the pipe.
func readLaunchRecord(ctx context.Context, file *os.File, maximum int) ([]byte, error) {
	return awaitLaunchRead(ctx, file, func() ([]byte, error) {
		return io.ReadAll(io.LimitReader(file, int64(maximum+1)))
	})
}

func awaitLaunchRead(ctx context.Context, file *os.File, read func() ([]byte, error)) ([]byte, error) {
	type result struct {
		bytes []byte
		err   error
	}
	done := make(chan result, 1)
	go func() {
		bytes, err := read()
		done <- result{bytes, err}
	}()
	select {
	case <-ctx.Done():
		_ = file.Close()
		return nil, ctx.Err()
	case out := <-done:
		return out.bytes, out.err
	}
}
