//go:build darwin || linux

package confine

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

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
	noExec := func(err error) bool { return errors.Is(err, syscall.ENOEXEC) }
	unreadable := func(err error) bool { return err != nil && !hidden(err) && !noExec(err) }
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
		"program started":                  {[]byte{launchReady}, func(err error) bool { return err == nil }, "committed"},
	} {
		t.Run(name, func(t *testing.T) {
			root, entry := launchFixtureEntry(t)
			inputs, err := CaptureProcessInputs(t.Context(), entry, NativeLaunchPaths(root), pinFixtureLimits())
			testutil.FailErr(t, "capture the launch", err)
			defer inputs.Close()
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
			err = ConfirmProcessLaunchWithDelivery(t.Context(), cmd, func(context.Context) (ProcessDelivery, error) {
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
