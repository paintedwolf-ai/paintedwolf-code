//go:build darwin

package confine_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

type darwinHostCapProbeResult struct {
	PowerdDenied       bool `json:"powerd_denied"`
	PowerMgmtDenied    bool `json:"power_mgmt_denied"`
	MountDenied        bool `json:"mount_denied"`
	UnmountDenied      bool `json:"unmount_denied"`
	OutsideWriteDenied bool `json:"outside_write_denied"`
}

func TestHostCapabilityProbeProcess(t *testing.T) {
	req, ok := readParentHostCapProbeRequest(os.Stdin)
	if !ok {
		return
	}
	if req.Probe != "seatbelt-capabilities" {
		fmt.Fprintf(os.Stderr, "unknown probe %q\n", req.Probe)
		os.Exit(2)
	}
	res, err := collectDarwinHostCapProbe(req.OutsidePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := json.NewEncoder(os.Stdout).Encode(res); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func collectDarwinHostCapProbe(outsidePath string) (darwinHostCapProbeResult, error) {
	var res darwinHostCapProbeResult
	var err error
	if res.PowerdDenied, err = confinetest.SandboxCheckGlobalNameDenied("mach-lookup", "com.apple.system.powerd"); err != nil {
		return res, err
	}
	if res.PowerMgmtDenied, err = confinetest.SandboxCheckGlobalNameDenied("mach-lookup", "com.apple.PowerManagement.control"); err != nil {
		return res, err
	}
	if res.MountDenied, err = confinetest.SandboxCheckDenied("file-mount"); err != nil {
		return res, err
	}
	if res.UnmountDenied, err = confinetest.SandboxCheckDenied("file-unmount"); err != nil {
		return res, err
	}
	if res.OutsideWriteDenied, err = confinetest.SandboxCheckPathDenied("file-write-data", outsidePath); err != nil {
		return res, err
	}
	return res, nil
}

func runDarwinHostCapProbe(t *testing.T, self string, c confine.Confinement, confined bool, outsidePath string) darwinHostCapProbeResult {
	t.Helper()
	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)
	payload := encodeHostCapProbeRequest(t, hostCapProbeRequest{
		Probe:       "seatbelt-capabilities",
		OutsidePath: outsidePath,
	})

	var cmd *exec.Cmd
	var cleanup func()
	if !confined {
		cmd = exec.CommandContext(t.Context(), testBin, hostCapProbeTestFlag)
		cleanup = func() {}
	} else {
		c.Roots = liveBoundaryRoots(c.Roots...)
		cmd, cleanup, err = confinetest.Command(t.Context(), self, testBin, []string{hostCapProbeTestFlag}, c)
		testutil.FailErr(t, "build confined host capability probe", err)
	}
	defer cleanup()
	cmd.Env = append(cmd.Environ(), hostCapProbeStdinEnv+"=1")
	cmd.Stdin = bytes.NewReader(payload)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, runErr := cmd.Output()
	if runErr != nil {
		t.Fatalf("darwin host capability probe (confined=%v) failed: %v\nstdout: %s\nstderr: %s", confined, runErr, stdout, stderr.String())
	}
	var res darwinHostCapProbeResult
	testutil.FailErr(t, "decode darwin host capability probe result", json.Unmarshal(stdout, &res))
	return res
}

func verifyPlatformHostCapabilities(t *testing.T, self string, c confine.Confinement, outsidePath string) {
	t.Helper()
	unconfined := runDarwinHostCapProbe(t, self, c, false, outsidePath)
	confined := runDarwinHostCapProbe(t, self, c, true, outsidePath)

	checks := []struct {
		name       string
		unconfined bool
		confined   bool
	}{
		{"powerd", unconfined.PowerdDenied, confined.PowerdDenied},
		{"power-management", unconfined.PowerMgmtDenied, confined.PowerMgmtDenied},
		{"file-mount", unconfined.MountDenied, confined.MountDenied},
		{"file-unmount", unconfined.UnmountDenied, confined.UnmountDenied},
		{"outside-write", unconfined.OutsideWriteDenied, confined.OutsideWriteDenied},
	}
	for _, tc := range checks {
		t.Run("seatbelt/"+tc.name, func(t *testing.T) {
			if tc.unconfined {
				t.Fatalf("%s reported sandbox-denied while unconfined", tc.name)
			}
			if !tc.confined {
				t.Fatalf("%s was not denied by the Seatbelt sandbox", tc.name)
			}
		})
	}

	t.Run("privilege-escalation/sudo-version", func(t *testing.T) {
		const sudoBin = "/usr/bin/sudo"
		if _, err := os.Stat(sudoBin); err != nil {
			t.Skipf("%s absent: %v", sudoBin, err)
		}
		unconfinedOut, err := exec.CommandContext(t.Context(), sudoBin, "-V").CombinedOutput()
		if err != nil {
			t.Fatalf("unconfined %s -V must succeed as OS control: %v (%q)", sudoBin, err, string(unconfinedOut))
		}
		if code, out := confinedRun(t, self, c, sudoBin, "-V"); code == 0 {
			t.Fatalf("confined %s -V must be refused by the Seatbelt sandbox; exit=0 out=%q", sudoBin, out)
		}
	})
}
