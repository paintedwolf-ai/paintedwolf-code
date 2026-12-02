package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/guidance"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	sessionSysVProbeEnv    = "PW_SESSION_SYSV_PROBE"
	sessionSysVTestFlag    = "-test.run=^TestLiveSysVIPCProbeProcess$"
	sessionSysVPrivateBody = "paintedwolf-sysv"
)

type sessionSysVPrivateResult struct {
	ShmBytesRead string `json:"shm_bytes_read"`
	SemBefore    int    `json:"sem_before"`
	SemAfter     int    `json:"sem_after"`
}

func TestLiveSysVIPCProbeProcess(t *testing.T) {
	if os.Getenv(sessionSysVProbeEnv) != "private" {
		return
	}
	res, err := runSessionSysVPrivateProbe()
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

func runSessionSysVPrivateProbe() (sessionSysVPrivateResult, error) {
	shmID, err := confinetest.SysVShmCreate(4096)
	if err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("shmget: %w", err)
	}
	shmRemoved := false
	defer func() {
		if !shmRemoved {
			_ = confinetest.SysVShmRemove(shmID)
		}
	}()
	if err := confinetest.SysVShmWrite(shmID, []byte(sessionSysVPrivateBody)); err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("shm write: %w", err)
	}
	gotBytes, err := confinetest.SysVShmRead(shmID, len(sessionSysVPrivateBody))
	if err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("shm read: %w", err)
	}
	if err := confinetest.SysVShmRemove(shmID); err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("shm remove: %w", err)
	}
	shmRemoved = true

	semID, err := confinetest.SysVSemCreate()
	if err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("semget: %w", err)
	}
	semRemoved := false
	defer func() {
		if !semRemoved {
			_ = confinetest.SysVSemRemove(semID)
		}
	}()
	semBefore, err := confinetest.SysVSemGetVal(semID)
	if err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("sem getval before: %w", err)
	}
	if err := confinetest.SysVSemAdd(semID, 1); err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("semop +1: %w", err)
	}
	semAfter, err := confinetest.SysVSemGetVal(semID)
	if err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("sem getval after: %w", err)
	}
	if err := confinetest.SysVSemRemove(semID); err != nil {
		return sessionSysVPrivateResult{}, fmt.Errorf("sem remove: %w", err)
	}
	semRemoved = true

	return sessionSysVPrivateResult{
		ShmBytesRead: string(gotBytes),
		SemBefore:    semBefore,
		SemAfter:     semAfter,
	}, nil
}

func TestLiveSysVIPCPrivateObjectsEmitNoRefusalsOrCardPlans(t *testing.T) {
	if testing.Short() {
		t.Skip("live confinement fixture requires -short=false")
	}
	var wantWitness confine.RefusalWitness
	switch runtime.GOOS {
	case "darwin":
		wantWitness = confine.WitnessKernel
	case "linux":
		caps, _ := confine.LinuxCapabilities()
		if !caps.Available() {
			t.Fatalf("linux confinement unavailable: %+v", caps)
		}
		wantWitness = confine.WitnessIncomplete
	default:
		t.Skip("darwin or linux sandbox required")
	}
	confinefixture.RequireRefusalReports(t)

	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)

	f := newCapabilityReviewFixture(t, false)
	broker := &WriteRootCheckpointBroker{Checkpoints: f.checkpoints, Runtime: f.checkpoints.write}

	roots := []string{f.context.ActiveRootPath()}
	if coverDir := os.Getenv("GOCOVERDIR"); coverDir != "" {
		roots = append(roots, coverDir)
	}
	c := &confine.Confinement{
		Roots:   roots,
		Network: confine.NetworkDeny,
	}
	lease, err := confine.BindAction(c, confine.EgressCommand{
		SessionID:   f.context.Identity.SessionID,
		ProjectID:   f.context.Identity.ProjectID,
		ToolName:    "command",
		CommandLine: "sysv-ipc-probe",
	})
	testutil.FailErr(t, "bind action", err)

	cmd, cleanup, err := confinetest.Command(t.Context(), testBin, testBin, []string{sessionSysVTestFlag}, *c)
	testutil.FailErr(t, "build confined command", err)
	cmd.Env = append(os.Environ(), sessionSysVProbeEnv+"=private")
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
	var got sessionSysVPrivateResult
	testutil.FailErr(t, "decode SysV IPC result", json.Unmarshal(stdout, &got))
	if got.ShmBytesRead != sessionSysVPrivateBody {
		t.Fatalf("shm bytes read = %q, want %q", got.ShmBytesRead, sessionSysVPrivateBody)
	}
	if got.SemBefore != 0 || got.SemAfter != 1 {
		t.Fatalf("semaphore values = (%d, %d), want (0, 1)", got.SemBefore, got.SemAfter)
	}
	if refusals.Witness != wantWitness {
		t.Fatalf("refusal witness = %q, want %q", refusals.Witness, wantWitness)
	}
	if len(refusals.Refusals) != 0 || refusals.Omitted != 0 {
		t.Fatalf("expected zero settled refusals, got %+v", refusals)
	}

	stamped := confine.StampRefusal("command", f.context.Identity.SessionID, confine.BoundaryOf(c), confine.RefusalContext{
		TerminationReason: "exited",
		Refusals:          refusals,
	})
	review := command.PathRefusalReview{
		SandboxWriteRootAsk: command.SandboxWriteRootAsk{
			SessionID:  f.context.Identity.SessionID,
			ProjectID:  f.context.Identity.ProjectID,
			ToolCallID: "sysv-ipc-call",
			ProjectDir: f.context.ActiveRootPath(),
			ToolName:   "command",
			Command:    "sysv-ipc-probe",
		},
		ActionID:    "sysv-ipc-action",
		Observation: stamped.Observation,
	}
	broker.ReviewPathRefusals(t.Context(), review)
	if len(f.checkpoints.requests) != 0 {
		t.Fatalf("benign SysV IPC produced %d approval card plans, want 0", len(f.checkpoints.requests))
	}
	review.Observation.FailedStages = []string{"sysv-ipc-probe"}
	broker.ReviewPathRefusals(t.Context(), review)
	if len(f.checkpoints.requests) != 0 {
		t.Fatalf("empty SysV IPC refusal list produced %d approval card plans even on failed stage, want 0", len(f.checkpoints.requests))
	}

	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "config"))
	mgr := newPostToolGuidanceManager(t)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}))
	sess := &api.Session{ID: f.context.Identity.SessionID}
	for _, obs := range []confine.Observation{stamped.Observation, review.Observation} {
		out, facts := mgr.ToolPolicy.AfterTool(ctx, sess, "command", map[string]any{}, "{}", 1, guidance.ToolResultFacts{Confine: obs})
		if len(facts.Codes) != 0 {
			t.Fatalf("benign SysV IPC produced recovery guidance codes %v (output=%q), want none", facts.Codes, out)
		}
	}
}
