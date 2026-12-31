//go:build unix

package confine_test

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The helper sets the requested limits and an ignored SIGHUP in itself just
// before it becomes the target, so the target starts with them.
func TestHelperAppliesProcessAttributesToTheTarget(t *testing.T) {
	nofile, err := confine.ChildResourceLimit(t.Context(), "nofile")
	testutil.FailErr(t, "read descriptor limit", err)
	if nofile.Soft > nofile.Hard || nofile.Soft < 64 {
		t.Fatalf("descriptor limit %+v", nofile)
	}
	c, ok := confine.DefaultConfinement(confine.Request{HostExecution: true, Roots: []string{t.TempDir()}})
	if !ok || c == nil {
		t.Fatal("host execution not selected")
	}
	self, err := os.Executable()
	testutil.FailErr(t, "helper binary", err)
	probe := []string{"-c", `ulimit -n; kill -HUP $$; echo survived`}
	for _, tc := range []struct {
		name         string
		ignoreParent bool
		attributes   confine.ProcessAttributes
		want         string
	}{
		{"limit and ignored hangup", false, confine.ProcessAttributes{Limits: []confine.ResourceLimit{{Resource: "nofile", Soft: 64, Hard: nofile.Hard}}, IgnoreHangup: true}, "64\nsurvived\n"},
		{"limit only", false, confine.ProcessAttributes{Limits: []confine.ResourceLimit{{Resource: "nofile", Soft: 48, Hard: nofile.Hard}}}, "48\n"},
		{"limit only with inherited ignored hangup", true, confine.ProcessAttributes{Limits: []confine.ResourceLimit{{Resource: "nofile", Soft: 48, Hard: nofile.Hard}}}, "48\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ignoreParent {
				signal.Ignore(syscall.SIGHUP)
				defer signal.Reset(syscall.SIGHUP)
			}
			boundary := *c
			boundary.Process = tc.attributes
			command, cleanup, err := confinetest.Command(t.Context(), self, "/bin/sh", probe, boundary)
			testutil.FailErr(t, "build command", err)
			defer cleanup()
			if !strings.Contains(strings.Join(command.Args, " "), "--resource-limit nofile="+strconv.FormatUint(tc.attributes.Limits[0].Soft, 10)) {
				t.Fatalf("helper argv lacks the limit: %v", command.Args)
			}
			out, err := command.Output()
			if string(out) != tc.want {
				t.Fatalf("target output %q, want %q", out, tc.want)
			}
			if tc.attributes.IgnoreHangup {
				if err != nil {
					t.Fatalf("ignored hangup exited with error: %v", err)
				}
			} else {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatalf("expected hangup termination error, got %v", err)
				}
				ws, ok := exitErr.ProcessState.Sys().(syscall.WaitStatus)
				if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGHUP {
					t.Fatalf("expected SIGHUP termination, got exit=%v waitStatus=%v", exitErr, ws)
				}
			}
		})
	}
}

func TestChildResourceLimitRefusesUnknownResources(t *testing.T) {
	for resource := range map[string]bool{"core": true, "fsize": true, "stack": true, "cpu": true, "nproc": true, "as": true} {
		if limit, err := confine.ChildResourceLimit(t.Context(), resource); err != nil || limit.Soft > limit.Hard {
			t.Errorf("%s: %+v, %v", resource, limit, err)
		}
	}
	if _, err := confine.ChildResourceLimit(t.Context(), "rss"); err == nil {
		t.Fatal("read an unsupported resource")
	}
}
