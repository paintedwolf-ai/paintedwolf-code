package pythonruntime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"sort"
	"strings"
	"testing"
	"time"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFlagAndErrnoRoundTrip(t *testing.T) {
	oflags := []experimentalsys.Oflag{
		experimentalsys.O_RDONLY,
		experimentalsys.O_WRONLY | experimentalsys.O_CREAT | experimentalsys.O_TRUNC,
		experimentalsys.O_RDWR | experimentalsys.O_APPEND | experimentalsys.O_EXCL,
		experimentalsys.O_RDONLY | experimentalsys.O_DIRECTORY | experimentalsys.O_NOFOLLOW,
	}
	for _, f := range oflags {
		got := OpenFlagsToOflag(OflagToOpenFlags(f))
		if got != f {
			t.Fatalf("oflag round-trip %v -> %v", f, got)
		}
	}

	errnos := []Errno{
		ErrnoSuccess, ErrnoENOENT, ErrnoEEXIST, ErrnoEACCES, ErrnoEPERM,
		ErrnoEISDIR, ErrnoENOTDIR, ErrnoEXDEV, ErrnoEINVAL, ErrnoEBADF,
		ErrnoEROFS, ErrnoEIO,
	}
	for _, e := range errnos {
		got := SysToErrno(ErrnoToSys(e))
		if got != e {
			t.Fatalf("errno round-trip %v -> %v", e, got)
		}
	}
}

func TestWorkspaceSysFSMediationAndStopLatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	latch := NewStopLatch(cancel)
	var outBuf bytes.Buffer
	sealedOut := NewSealedWriter(&outBuf, latch, 0)
	_, err := sealedOut.Write([]byte("before-stop"))
	testutil.FailErr(t, "write before stop", err)

	memWS := newMemWorkspaceAdapter(map[string][]byte{
		"hello.txt": []byte("world"),
	})

	var recordedOps []ReachedOperation
	var recordedOutcomes []OperationOutcome
	obs := &recordingObserver{
		admitFn: func(_ context.Context, op ReachedOperation) (OperationDecision, error) {
			recordedOps = append(recordedOps, op)
			if op.Target.RelPath == "denied.txt" {
				return OperationDecision{Kind: DecisionDeny, Errno: ErrnoEACCES}, nil
			}
			if op.Target.RelPath == "forbidden.txt" {
				return OperationDecision{
					Kind: DecisionStop,
					Stop: &TerminalStop{
						Code:        policycode.CommandEffectNotAllowed,
						Reason:      "sensitive path write blocked",
						OperationID: op.OperationID,
					},
				}, nil
			}
			return OperationDecision{Kind: DecisionAllow}, nil
		},
		outcomeFn: func(_ context.Context, _ string, outcome OperationOutcome) {
			recordedOutcomes = append(recordedOutcomes, outcome)
		},
	}

	meter := NewWorkMeter(0, 100, 0, latch)
	wfs := NewWorkspaceSysFS(WorkspaceSysFSConfig{
		Context:     ctx,
		ExecutionID: "exec-bridge",
		Namespace:   NamespaceWorkspace,
		RootID:      "root-1",
		Adapter:     memWS,
		Observer:    obs,
		Latch:       latch,
		Meter:       meter,
	})

	// 1. Allowed read crosses observer -> adapter -> outcome.
	f, errno := wfs.OpenFile("hello.txt", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("OpenFile(hello.txt) errno = %v", errno)
	}
	buf := make([]byte, 16)
	n, errno := f.Read(buf)
	if errno != 0 || string(buf[:n]) != "world" {
		t.Fatalf("Read = %q (errno=%v), want %q", string(buf[:n]), errno, "world")
	}
	if errno := f.Close(); errno != 0 {
		t.Fatalf("Close errno = %v", errno)
	}

	// 2. Recoverable deny returns EACCES without tripping StopLatch.
	_, errno = wfs.OpenFile("denied.txt", experimentalsys.O_RDONLY, 0)
	if errno != experimentalsys.EACCES {
		t.Fatalf("OpenFile(denied.txt) errno = %v, want EACCES", errno)
	}
	if latch.Stopped() {
		t.Fatal("DecisionDeny must not trip StopLatch")
	}

	// 3. Readdir streams directory entries and resets on Seek(0, SeekStart).
	dirF, errno := wfs.OpenFile(".", experimentalsys.O_RDONLY|experimentalsys.O_DIRECTORY, 0)
	if errno != 0 {
		t.Fatalf("OpenFile(.) errno = %v", errno)
	}
	entries, errno := dirF.Readdir(10)
	if errno != 0 || len(entries) != 1 || entries[0].Name != "hello.txt" {
		t.Fatalf("Readdir = %+v (errno=%v)", entries, errno)
	}
	if _, errno := dirF.Seek(0, io.SeekStart); errno != 0 {
		t.Fatalf("dir Seek errno = %v", errno)
	}
	entries2, errno := dirF.Readdir(10)
	if errno != 0 || len(entries2) != 1 {
		t.Fatalf("Readdir after seek = %+v (errno=%v)", entries2, errno)
	}
	_ = dirF.Close()

	// 4. DecisionStop latches StopLatch, cancels ctx, and seals stdout immediately.
	_, errno = wfs.OpenFile("forbidden.txt", experimentalsys.O_WRONLY|experimentalsys.O_CREAT, 0o644)
	if errno != experimentalsys.EACCES {
		t.Fatalf("OpenFile(forbidden.txt) errno = %v, want EACCES", errno)
	}
	if !latch.Stopped() || latch.Stop().Code != policycode.CommandEffectNotAllowed {
		t.Fatalf("expected policycode.CommandEffectNotAllowed latched, got %+v", latch.Stop())
	}
	if ctx.Err() == nil {
		t.Fatal("expected ctx cancelled on DecisionStop")
	}
	if _, err := sealedOut.Write([]byte("after-stop")); !errors.Is(err, ErrStreamSealed) {
		t.Fatalf("expected ErrStreamSealed after DecisionStop, got %v", err)
	}
	if outBuf.String() != "before-stop" {
		t.Fatalf("stdout leaked post-stop bytes: %q", outBuf.String())
	}

	// 5. Subsequent FS calls fail closed without consulting observer again.
	beforeOps := len(recordedOps)
	if _, errno := wfs.Stat("hello.txt"); errno != experimentalsys.EACCES {
		t.Fatalf("Stat after stop errno = %v, want EACCES", errno)
	}
	if len(recordedOps) != beforeOps {
		t.Fatalf("observer was invoked after StopLatch tripped")
	}
	if len(recordedOutcomes) == 0 || meter.HostWork() == 0 {
		t.Fatalf("expected recorded outcomes and host work > 0, got outcomes=%d hostWork=%d", len(recordedOutcomes), meter.HostWork())
	}
}

func TestHostWorkLimitTriggersStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	latch := NewStopLatch(cancel)
	meter := NewWorkMeter(0, 2, 0, latch)
	memWS := newMemWorkspaceAdapter(map[string][]byte{"a.txt": []byte("x")})
	wfs := NewWorkspaceSysFS(WorkspaceSysFSConfig{
		Context:     ctx,
		ExecutionID: "exec-host-limit",
		Adapter:     memWS,
		Latch:       latch,
		Meter:       meter,
	})

	_, _ = wfs.Stat("a.txt") // hostWork = 1
	_, _ = wfs.Stat("a.txt") // hostWork = 2 (at limit)
	if latch.Stopped() {
		t.Fatal("at-limit host work should not stop")
	}
	_, _ = wfs.Stat("a.txt") // hostWork = 3 (over limit -> stops)
	if !latch.Stopped() || latch.Stop().Code != policycode.PythonWorkLimitExceeded {
		t.Fatalf("expected policycode.PythonWorkLimitExceeded, got %+v", latch.Stop())
	}
}

func TestNullDeviceFS(t *testing.T) {
	var nd NullDeviceFS
	f, errno := nd.OpenFile("null", experimentalsys.O_RDWR, 0)
	if errno != 0 {
		t.Fatalf("OpenFile(null) errno = %v", errno)
	}
	defer f.Close()

	n, errno := f.Write([]byte("discard me"))
	if errno != 0 || n != 10 {
		t.Fatalf("Write = (%d, %v), want (10, 0)", n, errno)
	}
	buf := make([]byte, 8)
	n, errno = f.Read(buf)
	if errno != 0 || n != 0 {
		t.Fatalf("Read = (%d, %v), want (0, 0)", n, errno)
	}
	if _, errno := nd.OpenFile("other", experimentalsys.O_RDONLY, 0); errno != experimentalsys.ENOENT {
		t.Fatalf("OpenFile(other) errno = %v, want ENOENT", errno)
	}
	if errno := nd.Mkdir("sub", 0o755); errno != experimentalsys.EROFS {
		t.Fatalf("Mkdir errno = %v, want EROFS", errno)
	}
}

func TestGuestWorkLimitInterruptsWasmCalls(t *testing.T) {
	ctx := context.Background()
	rt, err := NewWazeroRuntime(ctx, RuntimeConfig{
		WasmBytes: wasmRecursiveCallsModule(),
	})
	testutil.FailErr(t, "new wazero runtime for guest work limit", err)
	defer rt.Close(ctx)

	res, err := rt.Execute(ctx, Invocation{
		ExecutionID: "guest-work-limit",
		Mode:        ModeCode,
		Code:        "pass",
		Limits: ResourceLimits{
			MaxGuestWork: 5,
			Timeout:      2 * time.Second,
		},
	})
	testutil.FailErr(t, "execute over guest work limit", err)
	if res.CleanCompletion {
		t.Fatal("expected CleanCompletion=false when guest work exceeds MaxGuestWork")
	}
	if res.Stop == nil || res.Stop.Code != policycode.PythonWorkLimitExceeded {
		t.Fatalf("expected policycode.PythonWorkLimitExceeded, got %+v (guestWork=%d)", res.Stop, res.Usage.GuestWork)
	}
	if res.Usage.GuestWork <= 5 {
		t.Fatalf("expected GuestWork > 5, got %d", res.Usage.GuestWork)
	}
}

func TestStagedBytesLimitEnforcedBeforeWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	latch := NewStopLatch(cancel)
	meter := NewWorkMeter(0, 0, 10, latch)
	memWS := newMemWorkspaceAdapter(nil)
	wfs := NewWorkspaceSysFS(WorkspaceSysFSConfig{
		Context:     ctx,
		ExecutionID: "exec-staged-limit",
		Adapter:     memWS,
		Latch:       latch,
		Meter:       meter,
	})

	f, errno := wfs.OpenFile("out.bin", experimentalsys.O_WRONLY|experimentalsys.O_CREAT, 0o644)
	if errno != 0 {
		t.Fatalf("OpenFile errno = %v", errno)
	}
	if wfs.OpenWriteDescriptors() != 1 {
		t.Fatalf("OpenWriteDescriptors = %d, want 1", wfs.OpenWriteDescriptors())
	}

	if n, errno := f.Write([]byte("12345")); errno != 0 || n != 5 {
		t.Fatalf("first write = (%d, %v), want (5, 0)", n, errno)
	}
	// Second write of 6 bytes would exceed 10 -> must fail BEFORE writing.
	if n, errno := f.Write([]byte("678901")); errno != experimentalsys.EACCES || n != 0 {
		t.Fatalf("over-limit write = (%d, %v), want (0, EACCES)", n, errno)
	}
	if !latch.Stopped() || latch.Stop().Code != policycode.PythonWorkLimitExceeded {
		t.Fatalf("expected policycode.PythonWorkLimitExceeded, got %+v", latch.Stop())
	}
	if meter.StagedBytes() != 5 {
		t.Fatalf("StagedBytes = %d, want 5 (over-limit write must not be charged)", meter.StagedBytes())
	}
	_ = f.Close()
	if wfs.OpenWriteDescriptors() != 0 {
		t.Fatalf("OpenWriteDescriptors after Close = %d, want 0", wfs.OpenWriteDescriptors())
	}
}

func TestWasmLoopFuelMeteringAtLimitAndOverLimit(t *testing.T) {
	ctx := context.Background()
	// wasmCountedLoopModule(5): 1 function entry + 5 loop iterations = 6 fuel units.
	rt, err := NewWazeroRuntime(ctx, RuntimeConfig{
		WasmBytes: wasmCountedLoopModule(5),
	})
	testutil.FailErr(t, "new wazero runtime for counted loop", err)
	defer rt.Close(ctx)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	stopped, err := rt.Execute(cancelled, Invocation{
		ExecutionID: "cancelled", Mode: ModeCode, Code: "pass", Limits: ResourceLimits{MaxGuestWork: 6},
	})
	testutil.FailErr(t, "cancel before fuel preparation", err)
	if stopped.Stop == nil || stopped.Stop.Code != policycode.PythonCancelled || rt.compiledMetered != nil {
		t.Fatalf("cancelled invocation stop=%+v compiled=%v", stopped.Stop, rt.compiledMetered != nil)
	}

	// Exact at-limit (6): passes cleanly with GuestWork == 6.
	resOK, err := rt.Execute(ctx, Invocation{
		ExecutionID: "loop-at-limit",
		Mode:        ModeCode,
		Code:        "pass",
		Limits:      ResourceLimits{MaxGuestWork: 6},
	})
	testutil.FailErr(t, "execute at-limit loop", err)
	if !resOK.CleanCompletion || resOK.ExitCode != 0 {
		t.Fatalf("at-limit loop failed: exit=%d clean=%v stop=%+v diag=%v", resOK.ExitCode, resOK.CleanCompletion, resOK.Stop, resOK.Diagnostics)
	}
	if rt.compiled != nil || rt.compiledMetered == nil {
		t.Fatal("metered execution should compile just the fuel variant")
	}
	if resOK.Usage.GuestWork != 6 {
		t.Fatalf("at-limit GuestWork = %d, want 6", resOK.Usage.GuestWork)
	}

	plain, err := rt.Execute(ctx, Invocation{ExecutionID: "plain", Mode: ModeCode, Code: "pass"})
	testutil.FailErr(t, "switch to plain guest", err)
	if !plain.CleanCompletion || plain.Usage.GuestWork != 0 || rt.compiled == nil {
		t.Fatalf("plain execution after fuel: %+v", plain)
	}

	// The next guest must still honor its independent fuel limit.
	resOver, err := rt.Execute(ctx, Invocation{
		ExecutionID: "loop-over-limit",
		Mode:        ModeCode,
		Code:        "pass",
		Limits:      ResourceLimits{MaxGuestWork: 5},
	})
	testutil.FailErr(t, "execute over-limit loop", err)
	if resOver.CleanCompletion {
		t.Fatal("over-limit loop must not report CleanCompletion=true")
	}
	if resOver.Stop == nil || resOver.Stop.Code != policycode.PythonWorkLimitExceeded {
		t.Fatalf("expected policycode.PythonWorkLimitExceeded, got %+v", resOver.Stop)
	}
}

// Every call instantiates the module prepared at construction, so a call's
// settlement depends only on its own limit: the first call, later calls and a
// fresh runtime agree, and an unlimited call is charged the fuel it burned.
func TestGuestWorkSettlementIsIndependentOfCallHistory(t *testing.T) {
	ctx := context.Background()
	type outcome struct {
		clean bool
		stop  policycode.Code
		work  uint64
	}
	run := func(t *testing.T, rt *WazeroRuntime, limit uint64) outcome {
		t.Helper()
		res, err := rt.Execute(ctx, Invocation{ExecutionID: "history", Mode: ModeCode, Code: "pass", Limits: ResourceLimits{MaxGuestWork: limit}})
		testutil.FailErr(t, "execute", err)
		out := outcome{clean: res.CleanCompletion, work: res.Usage.GuestWork}
		if res.Stop != nil {
			out.stop = res.Stop.Code
		}
		return out
	}
	for _, iters := range []byte{1, 5, 40, 63} { // one-byte signed LEB128 keeps 1..63 positive
		need := uint64(iters) + 1 // one function entry plus one charge per loop header
		limits := []uint64{0, need, need - 1, need + 7}
		fresh := map[uint64]outcome{}
		for _, limit := range limits {
			rt, err := NewWazeroRuntime(ctx, RuntimeConfig{WasmBytes: wasmCountedLoopModule(iters)})
			testutil.FailErr(t, "new runtime", err)
			fresh[limit] = run(t, rt, limit)
			testutil.FailErr(t, "close runtime", rt.Close(ctx))
		}
		for _, limit := range limits {
			want := outcome{clean: true, work: need}
			if limit == 0 {
				want.work = 0 // Without a limit the call is not measured.
			} else if limit < need {
				want = outcome{stop: policycode.PythonWorkLimitExceeded, work: limit + 1}
			}
			if fresh[limit] != want {
				t.Fatalf("%d iterations, limit %d on a fresh runtime: %+v, want %+v", iters, limit, fresh[limit], want)
			}
		}
		shared, err := NewWazeroRuntime(ctx, RuntimeConfig{WasmBytes: wasmCountedLoopModule(iters)})
		testutil.FailErr(t, "new shared runtime", err)
		for round := range 2 {
			for i := range limits {
				limit := limits[(i+round)%len(limits)]
				if got := run(t, shared, limit); got != fresh[limit] {
					t.Fatalf("%d iterations, limit %d after earlier calls: %+v, fresh runtime %+v", iters, limit, got, fresh[limit])
				}
			}
		}
		testutil.FailErr(t, "close shared runtime", shared.Close(ctx))
	}
}

// wasmCountedLoopModule builds a Wasm module whose _start loops `iters` times
// using a single in-function loop (no function calls inside the loop).
func wasmCountedLoopModule(iters byte) []byte {
	mod := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, wasmSection(1, []byte{0x01, 0x60, 0x00, 0x00})...)
	mod = append(mod, wasmSection(3, []byte{0x01, 0x00})...)
	mod = append(mod, wasmSection(5, []byte{0x01, 0x00, 0x01})...)
	exp := []byte{0x02}
	exp = append(exp, wasmString("memory")...)
	exp = append(exp, 0x02, 0x00)
	exp = append(exp, wasmString("_start")...)
	exp = append(exp, 0x00, 0x00)
	mod = append(mod, wasmSection(7, exp)...)
	body := []byte{
		0x01, 0x01, 0x7f, // 1 local of type i32 (local 0 = counter)
		0x41, iters, // i32.const iters
		0x21, 0x00, // local.set 0
		0x03, 0x40, // loop (void)
		0x20, 0x00, // local.get 0
		0x41, 0x01, // i32.const 1
		0x6b,       // i32.sub
		0x22, 0x00, // local.tee 0
		0x0d, 0x00, // br_if 0 (branch back if counter != 0)
		0x0b, // end loop
		0x0b, // end func
	}
	code := []byte{0x01}
	code = append(code, encodeULEB128(uint32(len(body)))...)
	code = append(code, body...)
	mod = append(mod, wasmSection(10, code)...)
	return mod
}

func TestRenameIsAdmittedWithBothPaths(t *testing.T) {
	var admitted []ReachedOperation
	adapter := newMemWorkspaceAdapter(map[string][]byte{"from.txt": []byte("x")})
	workspace := NewWorkspaceSysFS(WorkspaceSysFSConfig{
		Context: t.Context(), Adapter: adapter, RootID: "workspace",
		Observer: &recordingObserver{admitFn: func(_ context.Context, op ReachedOperation) (OperationDecision, error) {
			admitted = append(admitted, op)
			return OperationDecision{Kind: DecisionStop}, nil
		}},
	})
	if errno := workspace.RenameErrno("from.txt", "to.txt"); errno == ErrnoSuccess {
		t.Fatal("a stopped rename reported success")
	}
	if len(admitted) != 1 || admitted[0].Target.RelPath != "from.txt" || admitted[0].Destination == nil || admitted[0].Destination.RelPath != "to.txt" ||
		admitted[0].Destination.RootID != admitted[0].Target.RootID {
		t.Fatalf("admitted = %+v", admitted)
	}
	if _, moved := adapter.files["to.txt"]; moved {
		t.Fatal("a stopped rename moved the file")
	}
}

// --- In-memory WorkspaceAdapter and Observer test helpers ---

type recordingObserver struct {
	admitFn   func(context.Context, ReachedOperation) (OperationDecision, error)
	outcomeFn func(context.Context, string, OperationOutcome)
}

func (o *recordingObserver) Admit(ctx context.Context, op ReachedOperation) (OperationDecision, error) {
	if o.admitFn != nil {
		return o.admitFn(ctx, op)
	}
	return OperationDecision{Kind: DecisionAllow}, nil
}

func (o *recordingObserver) RecordOutcome(ctx context.Context, opID string, outcome OperationOutcome) {
	if o.outcomeFn != nil {
		o.outcomeFn(ctx, opID, outcome)
	}
}

type memWorkspaceAdapter struct {
	files map[string][]byte
}

func newMemWorkspaceAdapter(files map[string][]byte) *memWorkspaceAdapter {
	cp := make(map[string][]byte, len(files))
	for k, v := range files {
		cp[k] = append([]byte(nil), v...)
	}
	return &memWorkspaceAdapter{files: cp}
}

func (m *memWorkspaceAdapter) isDir(p string) bool {
	if p == "." {
		return true
	}
	prefix := p + "/"
	for k := range m.files {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

func (m *memWorkspaceAdapter) Open(_ context.Context, req OpenRequest) (GuestFile, Errno) {
	if m.isDir(req.Path) {
		return &memGuestFile{name: req.Path, isDir: true}, ErrnoSuccess
	}
	data, ok := m.files[req.Path]
	if !ok {
		if req.Flags&OpenCreate == 0 {
			return nil, ErrnoENOENT
		}
		m.files[req.Path] = nil
		data = nil
	}
	return &memGuestFile{name: req.Path, data: append([]byte(nil), data...)}, ErrnoSuccess
}

func (m *memWorkspaceAdapter) Stat(_ context.Context, p string) (StatInfo, Errno) {
	if m.isDir(p) {
		return StatInfo{Name: p, IsDir: true, Mode: fs.ModeDir | 0o755, Inode: 1}, ErrnoSuccess
	}
	data, ok := m.files[p]
	if !ok {
		return StatInfo{}, ErrnoENOENT
	}
	return StatInfo{Name: p, Size: int64(len(data)), Mode: 0o644, Inode: 2}, ErrnoSuccess
}

func (m *memWorkspaceAdapter) Lstat(ctx context.Context, p string) (StatInfo, Errno) {
	return m.Stat(ctx, p)
}

func (m *memWorkspaceAdapter) ReadDir(_ context.Context, p string) ([]DirEntry, Errno) {
	if !m.isDir(p) {
		return nil, ErrnoENOENT
	}
	seen := make(map[string]DirEntry)
	prefix := ""
	if p != "." {
		prefix = p + "/"
	}
	for k := range m.files {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rest := strings.TrimPrefix(k, prefix)
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			dirName := rest[:idx]
			seen[dirName] = DirEntry{Name: dirName, IsDir: true, Mode: fs.ModeDir | 0o755}
		} else {
			seen[rest] = DirEntry{Name: rest, Mode: 0o644}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]DirEntry, 0, len(names))
	for _, name := range names {
		out = append(out, seen[name])
	}
	return out, ErrnoSuccess
}

func (m *memWorkspaceAdapter) Mkdir(context.Context, string, fs.FileMode) Errno { return ErrnoSuccess }
func (m *memWorkspaceAdapter) Unlink(_ context.Context, p string) Errno {
	delete(m.files, p)
	return ErrnoSuccess
}
func (m *memWorkspaceAdapter) Rmdir(context.Context, string) Errno { return ErrnoSuccess }
func (m *memWorkspaceAdapter) Rename(_ context.Context, oldP, newP string) Errno {
	data, ok := m.files[oldP]
	if !ok {
		return ErrnoENOENT
	}
	m.files[newP] = data
	delete(m.files, oldP)
	return ErrnoSuccess
}
func (m *memWorkspaceAdapter) Readlink(context.Context, string) (string, Errno) {
	return "", ErrnoEINVAL
}
func (m *memWorkspaceAdapter) Settle(_ context.Context, clean bool) (*SettlementReport, error) {
	return &SettlementReport{CleanCompletion: clean}, nil
}

type memGuestFile struct {
	name  string
	isDir bool
	data  []byte
	pos   int64
}

func (f *memGuestFile) Read(p []byte) (int, Errno) {
	if f.isDir {
		return 0, ErrnoEISDIR
	}
	if f.pos >= int64(len(f.data)) {
		return 0, ErrnoSuccess
	}
	n := copy(p, f.data[f.pos:])
	f.pos += int64(n)
	return n, ErrnoSuccess
}

func (f *memGuestFile) Write(p []byte) (int, Errno) {
	if f.isDir {
		return 0, ErrnoEISDIR
	}
	f.data = append(f.data, p...)
	f.pos = int64(len(f.data))
	return len(p), ErrnoSuccess
}

func (f *memGuestFile) SeekGuest(offset int64, whence int) (int64, Errno) {
	switch whence {
	case io.SeekStart:
		f.pos = offset
	case io.SeekCurrent:
		f.pos += offset
	case io.SeekEnd:
		f.pos = int64(len(f.data)) + offset
	default:
		return 0, ErrnoEINVAL
	}
	return f.pos, ErrnoSuccess
}

func (f *memGuestFile) Truncate(size int64) Errno {
	if size < 0 {
		return ErrnoEINVAL
	}
	if size < int64(len(f.data)) {
		f.data = f.data[:size]
	}
	return ErrnoSuccess
}

func (f *memGuestFile) Sync() Errno { return ErrnoSuccess }
func (f *memGuestFile) Stat() (StatInfo, Errno) {
	return StatInfo{Name: f.name, Size: int64(len(f.data)), IsDir: f.isDir, Mode: 0o644, Inode: 2}, ErrnoSuccess
}
func (f *memGuestFile) Close() Errno { return ErrnoSuccess }

// wasmRecursiveCallsModule builds a Wasm module where _start calls helper() in
// a loop so each iteration invokes a guest function and charges guest work.
func wasmRecursiveCallsModule() []byte {
	mod := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	// Type 0: () -> ()
	mod = append(mod, wasmSection(1, []byte{0x01, 0x60, 0x00, 0x00})...)
	// Functions: 0 = _start (type 0), 1 = helper (type 0)
	mod = append(mod, wasmSection(3, []byte{0x02, 0x00, 0x00})...)
	// Memory: 1 page
	mod = append(mod, wasmSection(5, []byte{0x01, 0x00, 0x01})...)
	// Exports: "memory", "_start"
	exp := []byte{0x02}
	exp = append(exp, wasmString("memory")...)
	exp = append(exp, 0x02, 0x00)
	exp = append(exp, wasmString("_start")...)
	exp = append(exp, 0x00, 0x00)
	mod = append(mod, wasmSection(7, exp)...)
	// Code: func 0 loops calling func 1; func 1 is nop/return
	body0 := []byte{
		0x00,       // 0 locals
		0x03, 0x40, // loop
		0x10, 0x01, // call 1 (helper)
		0x0c, 0x00, // br 0
		0x0b, // end loop
		0x0b, // end func
	}
	body1 := []byte{0x00, 0x0b}
	code := []byte{0x02}
	code = append(code, encodeULEB128(uint32(len(body0)))...)
	code = append(code, body0...)
	code = append(code, encodeULEB128(uint32(len(body1)))...)
	code = append(code, body1...)
	mod = append(mod, wasmSection(10, code)...)
	return mod
}
