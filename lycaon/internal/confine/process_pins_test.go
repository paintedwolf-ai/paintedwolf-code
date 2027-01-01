//go:build darwin || linux

package confine

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/testutil"
)

type pinPathFixture struct {
	cwd     string
	allowed map[string]bool
	refused bool
}

func (p *pinPathFixture) OpenExecutable(ctx context.Context, path string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.refused || !p.allowed[path] {
		return nil, os.ErrPermission
	}
	return openNativeLaunchMetadata(path, false)
}
func (p *pinPathFixture) OpenCwd(ctx context.Context) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.refused {
		return nil, os.ErrPermission
	}
	return openNativeLaunchMetadata(p.cwd, true)
}
func pinFixtureLimits() LaunchVectorLimits {
	return LaunchVectorLimits{ArgumentBytes: 128 << 10, ArgvBytes: 1 << 20, EnvironmentBytes: 1 << 20, ExpandedFields: 16384}
}
func TestLaunchInputsKeepSelectionCwdAndCurrentAuthorityDistinct(t *testing.T) {
	root := t.TempDir()
	entry := filepath.Join(root, "fixture-script")
	if err := os.WriteFile(entry, []byte("#!/bin/sh\nprintf synthetic\n"), 0100); err != nil {
		testutil.FailErr(t, "write selected executable fixture", err)
	}
	paths := &pinPathFixture{cwd: root, allowed: map[string]bool{entry: true}}
	inputs, err := CaptureProcessInputs(t.Context(), entry, paths, pinFixtureLimits())
	if err != nil {
		testutil.FailErr(t, "capture admitted process inputs", err)
	}
	defer inputs.Close()
	if inputs.entry.path != entry {
		t.Fatal("selected entry changed")
	}
	if err := inputs.revalidate(t.Context()); err != nil {
		testutil.FailErr(t, "revalidate unchanged process inputs", err)
	}
	paths.refused = true
	if err := inputs.revalidate(t.Context()); !errors.Is(err, os.ErrPermission) {
		t.Fatal("held metadata waived current authority")
	}
	paths.refused = false
	if err := os.Rename(entry, entry+".old"); err != nil {
		testutil.FailErr(t, "retain selected executable before replacement", err)
	}
	if err := os.WriteFile(entry, []byte("#!/bin/sh\nprintf replacement\n"), 0700); err != nil {
		testutil.FailErr(t, "write replacement executable", err)
	}
	if err := inputs.revalidate(t.Context()); !errors.Is(err, ErrLaunchIdentityChanged) {
		t.Fatal("replaced selected entry accepted")
	}
}
func TestLaunchInputsRejectReplacedCwdClosedInputsAndCancelledCapture(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "cwd")
	if err := os.Mkdir(cwd, 0700); err != nil {
		testutil.FailErr(t, "create selected working directory", err)
	}
	entry := filepath.Join(root, "entry")
	if err := os.WriteFile(entry, []byte("native fixture"), 0100); err != nil {
		testutil.FailErr(t, "write working-directory executable", err)
	}
	paths := &pinPathFixture{cwd: cwd, allowed: map[string]bool{entry: true}}
	inputs, err := CaptureProcessInputs(t.Context(), entry, paths, pinFixtureLimits())
	if err != nil {
		testutil.FailErr(t, "capture working-directory inputs", err)
	}
	defer inputs.Close()
	if err := os.Rename(cwd, cwd+".old"); err != nil {
		testutil.FailErr(t, "retain original working directory", err)
	}
	if err := os.Mkdir(cwd, 0700); err != nil {
		testutil.FailErr(t, "create replacement working directory", err)
	}
	if err := inputs.revalidate(t.Context()); !errors.Is(err, ErrLaunchIdentityChanged) {
		t.Fatal("replaced cwd accepted")
	}
	if err := inputs.Close(); err != nil {
		testutil.FailErr(t, "close captured process inputs", err)
	}
	if err := inputs.revalidate(t.Context()); !errors.Is(err, ErrLaunchIdentityChanged) {
		t.Fatal("closed input reopened")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if inputs, err := CaptureProcessInputs(ctx, entry, paths, pinFixtureLimits()); inputs != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled capture accepted")
	}
}
func TestLaunchVectorLimitsRefuseBeforeCopyAndPreserveLiteralData(t *testing.T) {
	limits := LaunchVectorLimits{ArgumentBytes: 4, ArgvBytes: 6, EnvironmentBytes: 4, ExpandedFields: 2}
	if err := limits.checkCommand("abcd", []string{"ef"}, []string{"K=xy"}); err != nil {
		testutil.FailErr(t, "validate exact launch vector limits", err)
	}
	for _, c := range []struct {
		args, env []string
		dimension string
	}{{[]string{"abcde"}, nil, "argument_bytes"}, {[]string{"abcd", "efg"}, nil, "argv_bytes"}, {[]string{"a", "b", "c"}, nil, "expanded_fields"}, {[]string{"a"}, []string{"K=xyz"}, "environment_bytes"}} {
		var bound *LaunchVectorLimitError
		if err := limits.checkCommand(c.args[0], c.args[1:], c.env); !errors.As(err, &bound) || bound.Dimension != c.dimension {
			t.Fatal("wrong typed vector refusal")
		}
	}
	if err := limits.checkCommand("a\x00b", nil, nil); err == nil {
		t.Fatal("NUL admitted")
	}
	if err := limits.checkCommand("a", nil, []string{"K=a\x00b"}); err == nil {
		t.Fatal("environment NUL admitted")
	}
	if err := (LaunchVectorLimits{}).checkCommand("a", nil, nil); err == nil {
		t.Fatal("missing limits admitted")
	}
	if (&LaunchVectorLimitError{Dimension: "argv_bytes"}).Error() == "" {
		t.Fatal("empty LaunchVectorLimitError message")
	}
	platformErr := &PlatformLaunchLimitError{Maximum: 8, Observed: 16}
	if platformErr.Error() == "" || !errors.Is(platformErr, syscall.E2BIG) {
		t.Fatal("unexpected PlatformLaunchLimitError formatting or unwrap")
	}
}

type customPinPaths struct {
	openCwd  func(context.Context) (*os.File, error)
	openExec func(context.Context, string) (*os.File, error)
}

func (c customPinPaths) OpenCwd(ctx context.Context) (*os.File, error) {
	return c.openCwd(ctx)
}

func (c customPinPaths) OpenExecutable(ctx context.Context, path string) (*os.File, error) {
	return c.openExec(ctx, path)
}

func TestLaunchInputAndHandoffValidationRefusals(t *testing.T) {
	root := t.TempDir()
	entry := filepath.Join(root, "entry")
	testutil.FailErr(t, "write fixture entry", os.WriteFile(entry, []byte("fixture"), 0o700))

	if _, err := CaptureProcessInputs(t.Context(), "relative", NativeLaunchPaths(root), pinFixtureLimits()); err == nil {
		t.Fatal("relative executable path accepted")
	}
	if _, err := CaptureProcessInputs(t.Context(), entry, NativeLaunchPaths(root), LaunchVectorLimits{}); err == nil {
		t.Fatal("zero vector limits accepted")
	}
	if _, err := CaptureProcessInputs(t.Context(), entry, customPinPaths{
		openCwd:  func(context.Context) (*os.File, error) { return nil, nil },
		openExec: func(context.Context, string) (*os.File, error) { return nil, nil },
	}, pinFixtureLimits()); err == nil {
		t.Fatal("nil cwd handle accepted")
	}
	if _, err := CaptureProcessInputs(t.Context(), entry, customPinPaths{
		openCwd:  func(context.Context) (*os.File, error) { return os.Open(entry) },
		openExec: func(context.Context, string) (*os.File, error) { return nil, nil },
	}, pinFixtureLimits()); err == nil {
		t.Fatal("regular file cwd accepted")
	}
	if _, err := CaptureProcessInputs(t.Context(), entry, customPinPaths{
		openCwd:  func(context.Context) (*os.File, error) { return os.Open(root) },
		openExec: func(context.Context, string) (*os.File, error) { return nil, nil },
	}, pinFixtureLimits()); err == nil {
		t.Fatal("nil executable handle accepted")
	}
	if _, err := CaptureProcessInputs(t.Context(), entry, customPinPaths{
		openCwd:  func(context.Context) (*os.File, error) { return os.Open(root) },
		openExec: func(context.Context, string) (*os.File, error) { return os.Open(root) },
	}, pinFixtureLimits()); err == nil {
		t.Fatal("directory executable handle accepted")
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	nativePaths := NativeLaunchPaths(root)
	if _, err := nativePaths.OpenCwd(canceled); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled OpenCwd")
	}
	if _, err := nativePaths.OpenExecutable(canceled, entry); !errors.Is(err, context.Canceled) {
		t.Fatal("expected canceled OpenExecutable")
	}

	if _, err := BindProcessInputs(t.Context(), exec.Command("true"), nil, entry, "true", nil, nil, nil); err == nil {
		t.Fatal("nil inputs accepted in BindProcessInputs")
	}
	if err := ValidateProcessInputs(t.Context(), exec.Command("true")); err == nil {
		t.Fatal("unprepared command accepted in ValidateProcessInputs")
	}
	if err := ConfirmProcessLaunch(t.Context(), exec.Command("true")); err == nil {
		t.Fatal("unprepared command accepted in ConfirmProcessLaunch")
	}

	inputs, err := CaptureProcessInputs(t.Context(), entry, nativePaths, pinFixtureLimits())
	testutil.FailErr(t, "capture inputs for double bind", err)
	defer inputs.Close()
	cmd := exec.Command("true")
	cleanup, err := BindProcessInputs(t.Context(), cmd, inputs, entry, "true", nil, nil, func(context.Context) error { return nil })
	testutil.FailErr(t, "first bind process inputs", err)
	defer cleanup()
	if _, err := BindProcessInputs(t.Context(), exec.Command("true"), inputs, entry, "true", nil, nil, func(context.Context) error { return nil }); !errors.Is(err, ErrLaunchIdentityChanged) {
		t.Fatal("second bind on same inputs accepted")
	}

	if (*ExecDeniedError)(nil).Error() == "" || (*CommandNotFoundError)(nil).Error() == "" {
		t.Fatal("nil helper failure error string empty")
	}
	if ClassifyExecError(entry, nil) != nil {
		t.Fatal("nil exec error classified as non-nil")
	}
	if id, ok := (*ownedLoopbackRegistration)(nil).resolve(t.Context(), EgressCommand{}, netip.AddrPort{}); id != "" || ok {
		t.Fatal("nil owned loopback registration resolved")
	}
	if id, ok := egressBroker.ownedLoopbackFor(t.Context(), "missing", netip.AddrPort{}); id != "" || ok {
		t.Fatal("invalid endpoint resolved for owned loopback")
	}
	ep := egressproxy.Endpoint{Host: "127.0.0.1", Port: 8080}
	// Unregistered token is a safe no-op.
	egressBroker.reportLoopbackOwnershipRefusal(t.Context(), "test-lineage-refusal", ep)
	egressBroker.mu.Lock()
	unregLen := len(egressBroker.egress["test-lineage-refusal"])
	egressBroker.mu.Unlock()
	if unregLen != 0 {
		t.Fatalf("unregistered token recorded %d observations, want 0", unregLen)
	}

	// Registered isolated token retains its prior allowed observation alongside
	// repeated attributed refusals.
	const tok = "test-lineage-refusal-registered"
	egressBroker.mu.Lock()
	egressBroker.tokens[tok] = EgressCommand{SessionID: "sess-refusal", ToolCallID: "tc-refusal"}
	egressBroker.mu.Unlock()
	t.Cleanup(func() {
		egressBroker.mu.Lock()
		delete(egressBroker.tokens, tok)
		delete(egressBroker.egress, tok)
		delete(egressBroker.egressOmitted, tok)
		egressBroker.mu.Unlock()
	})
	egressBroker.observeEndpoint(tok, ep, true, nil)
	egressBroker.reportLoopbackOwnershipRefusal(t.Context(), tok, ep)
	egressBroker.reportLoopbackOwnershipRefusal(t.Context(), tok, ep)
	egressBroker.mu.Lock()
	obs := append([]EgressHost(nil), egressBroker.egress[tok]...)
	omitted := egressBroker.egressOmitted[tok]
	egressBroker.mu.Unlock()
	if omitted != 0 || len(obs) != 2 {
		t.Fatalf("registered token observations = %+v (omitted=%d), want 2 distinct entries", obs, omitted)
	}
	var sawAllowed, sawRefused bool
	for _, entry := range obs {
		if entry.Allowed && entry.Attempts == 1 {
			sawAllowed = true
		}
		if !entry.Allowed && entry.Attempts == 2 && entry.Outcome == "authority_refused" {
			sawRefused = true
		}
	}
	if !sawAllowed || !sawRefused {
		t.Fatalf("registered token observations missing allowed or attributed refusal: %+v", obs)
	}
}

type recordedDelivery struct{ outcome string }

func (d *recordedDelivery) Commit(context.Context) { d.outcome = "committed" }
func (d *recordedDelivery) Unconfirmed()           { d.outcome = "unconfirmed" }

func launchFixtureEntry(t *testing.T) (root, entry string) {
	t.Helper()
	root = t.TempDir()
	entry = filepath.Join(root, "entry")
	testutil.FailErr(t, "write the program", os.WriteFile(entry, []byte("fixture"), 0o700))
	return root, entry
}

func TestHelperReportDecidesTheLaunch(t *testing.T) {
	execFailed := binary.LittleEndian.AppendUint32([]byte{launchExecFailed}, uint32(syscall.ENOEXEC))
	hidden := func(err error) bool {
		var folder *StartFolderError
		return errors.As(err, &folder) && folder.Cause == nil
	}
	denied := func(err error) bool {
		var denial *ExecDeniedError
		return errors.As(err, &denial) && denial.Path == "true" && errors.Is(err, syscall.EACCES)
	}
	setup := func(err error) bool { return errors.Is(err, syscall.EACCES) && !asExecDenied(err) }
	noExec := func(err error) bool { return errors.Is(err, syscall.ENOEXEC) }
	unreadable := func(err error) bool { return err != nil && !hidden(err) && !noExec(err) }
	line, err := lineage.Open("command:call_1", "helper-session")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = line.Close() })
	helpers := launchHelpersRecord([]int{os.Getpid(), os.Getppid()})
	started := func(err error) bool { return err == nil }
	for name, test := range map[string]struct {
		report   []byte
		want     func(error) bool
		delivery string
	}{
		"no report":                        {nil, unreadable, "not prepared"},
		"unknown report":                   {[]byte{9}, unreadable, "not prepared"},
		"start folder hidden":              {[]byte{launchStartFolderUnavailable}, hidden, "not prepared"},
		"program refused before the start": {execFailed, noExec, "not prepared"},
		"refusal without its reason":       {execFailed[:2], unreadable, "not prepared"},
		"program refused at the start":     {append([]byte{launchReady}, execFailed...), noExec, ""},
		"unknown report at the start":      {[]byte{launchReady, 9}, unreadable, "unconfirmed"},
		"setup access error":               {binary.LittleEndian.AppendUint32([]byte{launchReady, launchExecFailed}, uint32(syscall.EACCES)), setup, ""},
		"kernel exec denied":               {binary.LittleEndian.AppendUint32([]byte{launchReady, launchExecReturned}, uint32(syscall.EACCES)), denied, ""},
		"program started":                  {[]byte{launchReady}, started, "committed"},
		"sandboxed program started":        {append(slices.Clone(helpers), launchReady), started, "committed"},
		"helpers without a program":        {helpers, unreadable, "not prepared"},
		"helpers cut short":                {helpers[:4], unreadable, "not prepared"},
	} {
		t.Run(name, func(t *testing.T) {
			root, entry := launchFixtureEntry(t)
			inputs, err := CaptureProcessInputs(t.Context(), entry, NativeLaunchPaths(root), pinFixtureLimits())
			testutil.FailErr(t, "capture the launch", err)
			defer inputs.Close()
			inputs.AttributeTo(Confinement{lineage: line})
			cmd := exec.Command("true")
			cleanup, err := BindProcessInputs(t.Context(), cmd, inputs, entry, "true", nil, nil, func(context.Context) error { return nil })
			testutil.FailErr(t, "bind the launch", err)
			defer cleanup()
			value, _ := processHandoffs.Load(cmd)
			state := value.(*processHandoff)
			// The helper holds its own end of the release pipe while the host confirms.
			release, err := unix.Dup(int(state.releaseRead.Fd()))
			testutil.FailErr(t, "hold the release pipe", err)
			defer func() { _ = unix.Close(release) }()
			_, err = state.readyWrite.Write(test.report)
			testutil.FailErr(t, "report as the helper", err)

			delivery := &recordedDelivery{outcome: "not prepared"}
			err = ConfirmProcessLaunchWithDelivery(t.Context(), cmd, func(ctx context.Context) (ProcessDelivery, error) {
				if _, limited := ctx.Deadline(); limited {
					t.Error("the launch has a time limit its caller did not set")
				}
				delivery.outcome = ""
				return delivery, nil
			})
			if !test.want(err) {
				t.Errorf("launch outcome: %v", err)
			}
			if delivery.outcome != test.delivery {
				t.Errorf("delivery %q, want %q", delivery.outcome, test.delivery)
			}
		})
	}
	for _, pid := range []int{os.Getpid(), os.Getppid()} {
		if !slices.ContainsFunc(lineage.SessionHelpers("helper-session"), func(p lineage.ProcessIdentity) bool { return p.PID == pid }) {
			t.Errorf("the launch did not keep helper %d", pid)
		}
	}
	if other := lineage.SessionHelpers("another-session"); len(other) != 0 {
		t.Errorf("another session has the helpers %+v", other)
	}
}

func TestStartFolderThatCannotBeOpenedIsNamed(t *testing.T) {
	root, entry := launchFixtureEntry(t)
	capture := func(ctx context.Context, open func(context.Context) (*os.File, error)) error {
		paths := customPinPaths{openCwd: open, openExec: NativeLaunchPaths(root).OpenExecutable}
		inputs, err := CaptureProcessInputs(ctx, entry, paths, pinFixtureLimits())
		if err == nil {
			_ = inputs.Close()
		}
		return err
	}
	for name, open := range map[string]func(context.Context) (*os.File, error){
		"missing": func(context.Context) (*os.File, error) { return os.Open(filepath.Join(root, "missing")) },
		"closed while it is inspected": func(context.Context) (*os.File, error) {
			folder, err := os.Open(root)
			if err == nil {
				err = folder.Close()
			}
			return folder, err
		},
	} {
		var folder *StartFolderError
		if err := capture(t.Context(), open); !errors.As(err, &folder) || folder.Cause == nil {
			t.Errorf("%s: %v, want the start folder and the cause", name, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	var folder *StartFolderError
	err := capture(ctx, func(context.Context) (*os.File, error) {
		cancel()
		return nil, os.ErrNotExist
	})
	if !errors.Is(err, context.Canceled) || errors.As(err, &folder) {
		t.Errorf("a cancelled launch: %v, want the cancellation", err)
	}
}
