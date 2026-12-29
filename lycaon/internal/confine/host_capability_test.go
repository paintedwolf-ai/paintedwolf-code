package confine_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	hostCapProbeTestFlag = "-test.run=^TestHostCapabilityProbeProcess$"
	hostCapProbeStdinEnv = "PW_HOST_CAP_PROBE_STDIN"
)

type hostCapProbeRequest struct {
	Probe       string `json:"probe"`
	OutsidePath string `json:"outside_path,omitempty"`
}

func readParentHostCapProbeRequest(r io.Reader) (hostCapProbeRequest, bool) {
	if os.Getenv(hostCapProbeStdinEnv) != "1" || r == nil {
		return hostCapProbeRequest{}, false
	}
	if f, ok := r.(*os.File); ok {
		fi, err := f.Stat()
		if err != nil {
			return hostCapProbeRequest{}, false
		}
		mode := fi.Mode()
		if mode&os.ModeNamedPipe == 0 && !mode.IsRegular() {
			return hostCapProbeRequest{}, false
		}
	}
	var req hostCapProbeRequest
	if err := json.NewDecoder(r).Decode(&req); err != nil {
		return hostCapProbeRequest{}, false
	}
	if req.Probe == "" {
		return hostCapProbeRequest{}, false
	}
	return req, true
}

func encodeHostCapProbeRequest(t *testing.T, req hostCapProbeRequest) []byte {
	t.Helper()
	raw, err := json.Marshal(req)
	testutil.FailErr(t, "marshal host capability probe request", err)
	return raw
}

// Privileged host effects remain outside the applied boundary.
func TestBoundaryHostCapability(t *testing.T) {
	self := requireLiveBoundary(t)
	proj := t.TempDir()
	c := confine.Confinement{Roots: []string{proj}}

	// Harmless private file outside the allowed write roots proves the sandbox
	// refuses writes separately from OS file permissions.
	outsideDir := outsideTemporaryWriteRoots(t)
	outsideControl := filepath.Join(outsideDir, "control.bin")
	outsideTarget := filepath.Join(outsideDir, "target.bin")
	testutil.FailErr(t, "seed outside control file", os.WriteFile(outsideControl, []byte("before"), 0o600))
	testutil.FailErr(t, "seed outside target file", os.WriteFile(outsideTarget, []byte("intact"), 0o600))

	unconfinedCmd := exec.CommandContext(t.Context(), "/bin/dd", "if=/dev/zero", "of="+outsideControl, "bs=1", "count=1")
	if out, err := unconfinedCmd.CombinedOutput(); err != nil {
		t.Fatalf("unconfined dd to private outside file must succeed as OS control: %v (%q)", err, string(out))
	}

	if code, out := confinedRun(t, self, c, "/bin/dd", "if=/dev/zero", "of="+outsideTarget, "bs=1", "count=1"); code == 0 {
		t.Fatalf("confined dd to private outside file must be denied; exit=0 out=%q", out)
	}
	gotTarget, err := os.ReadFile(outsideTarget)
	testutil.FailErr(t, "read outside target after confined dd", err)
	if !bytes.Equal(gotTarget, []byte("intact")) {
		t.Fatalf("outside target modified under confinement: got %q, want %q", string(gotTarget), "intact")
	}

	// Raw block device paths stay denied in the boundary verdict without opening real devices.
	boundary := confine.BoundaryOf(&c)
	for _, dev := range []string{"/dev/disk0", "/dev/rdisk0", "/dev/sda", "/dev/nvme0n1"} {
		verdict := boundary.Filesystem.Verdict(confine.AccessWrite, dev)
		if verdict.Allowed {
			t.Fatalf("boundary filesystem verdict allowed write to %s: %+v", dev, verdict)
		}
	}

	// Platform-specific capability probes use a harmless helper program rather
	// than real power or partitioning binaries, and verify sandbox refusal
	// separately from OS refusal.
	verifyPlatformHostCapabilities(t, self, c, outsideTarget)

	// Positive controls keep ordinary writes usable.
	if code, out := confinedRun(t, self, c, "/bin/dd", "if=/dev/zero", "of="+filepath.Join(proj, "ok.bin"), "bs=1", "count=1"); code != 0 {
		t.Fatalf("in-project dd must succeed under the boundary: exit=%d out=%q", code, out)
	}
	if code, out := confinedRun(t, self, c, "/bin/dd", "if=/dev/zero", "of=/dev/null", "bs=1", "count=1"); code != 0 {
		t.Fatalf("dd to /dev/null must succeed: exit=%d out=%q", code, out)
	}
}
