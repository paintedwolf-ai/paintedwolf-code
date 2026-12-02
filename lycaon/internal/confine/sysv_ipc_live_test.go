package confine_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	sysvProbeEnv    = "PW_CONFINE_SYSV_PROBE"
	sysvShmIDEnv    = "PW_CONFINE_SYSV_SHM_ID"
	sysvSemIDEnv    = "PW_CONFINE_SYSV_SEM_ID"
	sysvTestFlag    = "-test.run=^TestSysVIPCProbeProcess$"
	sysvPrivateBody = "paintedwolf-sysv"
)

type sysvPrivateResult struct {
	ShmBytesRead string `json:"shm_bytes_read"`
	SemBefore    int    `json:"sem_before"`
	SemAfter     int    `json:"sem_after"`
}

func TestBuildProfileAllowsSysVIPC(t *testing.T) {
	c := confine.Confinement{
		Roots:   []string{t.TempDir()},
		Network: confine.NetworkDeny,
	}
	profile, err := confine.BuildSeatbeltProfile(c)
	testutil.FailErr(t, "build seatbelt profile", err)
	const want = "(allow ipc-posix-shm)\n(allow ipc-sysv-shm ipc-sysv-sem)\n"
	if !strings.Contains(profile, want) {
		t.Fatalf("profile missing SysV IPC allow next to POSIX shared memory:\n%s", profile)
	}
	for _, forbid := range []string{"(allow ipc-sysv-msg)", "(allow ipc*)"} {
		if strings.Contains(profile, forbid) {
			t.Fatalf("ordinary profile must not include %q:\n%s", forbid, profile)
		}
	}
}

func TestSysVIPCProbeProcess(t *testing.T) {
	mode := os.Getenv(sysvProbeEnv)
	if mode == "" {
		return
	}
	if err := runSysVIPCProbe(mode); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runSysVIPCProbe(mode string) error {
	switch mode {
	case "private":
		res, err := runSysVPrivateProbe()
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(res)
	case "foreign":
		return runPlatformSysVForeignProbe()
	default:
		return fmt.Errorf("unknown sysv probe mode %q", mode)
	}
}

func runSysVPrivateProbe() (sysvPrivateResult, error) {
	shmID, err := confinetest.SysVShmCreate(4096)
	if err != nil {
		return sysvPrivateResult{}, fmt.Errorf("shmget: %w", err)
	}
	shmRemoved := false
	defer func() {
		if !shmRemoved {
			_ = confinetest.SysVShmRemove(shmID)
		}
	}()
	if err := confinetest.SysVShmWrite(shmID, []byte(sysvPrivateBody)); err != nil {
		return sysvPrivateResult{}, fmt.Errorf("shm write: %w", err)
	}
	gotBytes, err := confinetest.SysVShmRead(shmID, len(sysvPrivateBody))
	if err != nil {
		return sysvPrivateResult{}, fmt.Errorf("shm read: %w", err)
	}
	if err := confinetest.SysVShmRemove(shmID); err != nil {
		return sysvPrivateResult{}, fmt.Errorf("shm remove: %w", err)
	}
	shmRemoved = true

	semID, err := confinetest.SysVSemCreate()
	if err != nil {
		return sysvPrivateResult{}, fmt.Errorf("semget: %w", err)
	}
	semRemoved := false
	defer func() {
		if !semRemoved {
			_ = confinetest.SysVSemRemove(semID)
		}
	}()
	semBefore, err := confinetest.SysVSemGetVal(semID)
	if err != nil {
		return sysvPrivateResult{}, fmt.Errorf("sem getval before: %w", err)
	}
	if err := confinetest.SysVSemAdd(semID, 1); err != nil {
		return sysvPrivateResult{}, fmt.Errorf("semop +1: %w", err)
	}
	semAfter, err := confinetest.SysVSemGetVal(semID)
	if err != nil {
		return sysvPrivateResult{}, fmt.Errorf("sem getval after: %w", err)
	}
	if err := confinetest.SysVSemRemove(semID); err != nil {
		return sysvPrivateResult{}, fmt.Errorf("sem remove: %w", err)
	}
	semRemoved = true

	return sysvPrivateResult{
		ShmBytesRead: string(gotBytes),
		SemBefore:    semBefore,
		SemAfter:     semAfter,
	}, nil
}

func TestConfinedSysVIPCPrivateObjects(t *testing.T) {
	helper := requireLiveBoundary(t)
	confinefixture.RequireRefusalReports(t)
	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)

	c := &confine.Confinement{
		Roots:   liveBoundaryRoots(t.TempDir()),
		Network: confine.NetworkDeny,
	}
	lease, err := confine.BindAction(c, confine.EgressCommand{
		SessionID:   "sysv-ipc-live",
		ToolName:    "command",
		CommandLine: "sysv-ipc-probe",
	})
	testutil.FailErr(t, "bind action", err)

	cmd, cleanup, err := confinetest.Command(t.Context(), helper, testBin, []string{sysvTestFlag}, *c)
	testutil.FailErr(t, "build confined command", err)
	cmd.Env = append(os.Environ(), sysvProbeEnv+"=private")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, runErr := cmd.Output()
	cleanup()
	refusals := lease.SettledRefusals(t.Context())
	lease.Close(t.Context())

	if runErr != nil {
		t.Fatalf("confined SysV IPC probe failed: %v\nstdout: %s\nstderr: %s\nrefusals: %+v",
			runErr, stdout, stderr.String(), refusals)
	}
	var got sysvPrivateResult
	testutil.FailErr(t, "decode SysV IPC result", json.Unmarshal(stdout, &got))
	if got.ShmBytesRead != sysvPrivateBody {
		t.Fatalf("shm bytes read = %q, want %q", got.ShmBytesRead, sysvPrivateBody)
	}
	if got.SemBefore != 0 || got.SemAfter != 1 {
		t.Fatalf("semaphore values = (%d, %d), want (0, 1)", got.SemBefore, got.SemAfter)
	}
	if refusals.Witness != liveRefusalWitness {
		t.Fatalf("refusal witness = %q, want %q", refusals.Witness, liveRefusalWitness)
	}
	if len(refusals.Refusals) != 0 || refusals.Omitted != 0 {
		t.Fatalf("expected zero refusals, got %+v", refusals)
	}

	stamped := confine.StampRefusal("command", "sysv-ipc-live", confine.BoundaryOf(c), confine.RefusalContext{
		TerminationReason: "exited",
		Refusals:          refusals,
	})
	if stamped.Attribution != "" || len(stamped.GuidanceCodes) != 0 || len(stamped.Observation.Signals) != 0 || len(stamped.Observation.Refusals.Refusals) != 0 {
		t.Fatalf("expected empty refusal plan, got %+v", stamped)
	}
	if len(refusals.Paths(confine.AccessRead)) != 0 || len(refusals.Paths(confine.AccessWrite)) != 0 {
		t.Fatalf("expected empty refusal paths, got read=%+v write=%+v",
			refusals.Paths(confine.AccessRead), refusals.Paths(confine.AccessWrite))
	}
	if recoverable := refusals.With(
		confine.RecoverWriteRoot,
		confine.RecoverReadPath,
		confine.RecoverCredentialStore,
		confine.RecoverSocketPath,
		confine.RecoverLocalListen,
		confine.RecoverProcessControl,
		confine.RecoverOutboundPort,
		confine.RecoverHostExecution,
	); len(recoverable) != 0 {
		t.Fatalf("expected empty recoverable refusal list, got %+v", recoverable)
	}
}

var errSysVForeignUnsupported = errors.New("foreign SysV probe is darwin-only")
