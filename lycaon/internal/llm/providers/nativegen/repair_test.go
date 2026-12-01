package nativegen

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func repairFixture(t *testing.T) *Runtime {
	t.Helper()
	_, runtime := fixtureProvider(t)
	testutil.FailErr(t, "warm repair fixture", runtime.Warm(t.Context(), DefaultModelID))
	manifest := runtime.loaded.process.lease.Manifest
	raw, err := json.Marshal(modelstore.SignedManifest{Manifest: manifest, Signature: "fixture"})
	testutil.FailErr(t, "encode repair seed", err)
	runtime.config.SeedDirectory = t.TempDir()
	testutil.FailErr(t, "write seed manifest", os.WriteFile(filepath.Join(runtime.config.SeedDirectory, "manifest.json"), raw, 0o600))
	testutil.FailErr(t, "write seed payload", os.WriteFile(filepath.Join(runtime.config.SeedDirectory, "model.gguf"), []byte("fixture weights"), 0o600))
	for _, asset := range manifest.Files {
		raw, err := os.ReadFile(filepath.Join(runtime.loaded.process.lease.Dir, asset.Name))
		testutil.FailErr(t, "read fixture seed asset", err)
		testutil.FailErr(t, "write fixture seed asset", os.WriteFile(filepath.Join(runtime.config.SeedDirectory, asset.Name), raw, 0o600))
	}
	return runtime
}

func TestRepairReapsReaderBeforeReplacingDamagedRevision(t *testing.T) {
	runtime := repairFixture(t)
	previous := runtime.loaded.process
	testutil.FailErr(t, "remove installed payload", os.Remove(filepath.Join(previous.lease.Dir, "model.gguf")))
	testutil.FailErr(t, "repair installed payload", runtime.Repair(t.Context()))
	select {
	case <-previous.done:
	default:
		t.Fatal("repair retained the previous reader")
	}
	if runtime.generation != 2 || runtime.loaded.process == previous {
		t.Fatal("repair did not load a new process")
	}
	if runtime.config.HostMemory.Snapshot().ReservedBytes != 768<<20 || runtime.config.DeviceMemory.Snapshot().ReservedBytes != 256<<20 {
		t.Fatal("repair did not replace memory reservations")
	}
	if got := runtime.config.ModelStore.Status(DefaultModelID, "vulkan"); got.State != modelstore.StateReady {
		t.Fatalf("repaired store: %+v", got)
	}
}

func TestRepairFailureCanBeRetriedWithoutRestartingHost(t *testing.T) {
	runtime := repairFixture(t)
	installed := filepath.Join(runtime.loaded.process.lease.Dir, "model.gguf")
	testutil.FailErr(t, "make installed fixture writable", os.Chmod(installed, 0o600))
	testutil.FailErr(t, "damage installed payload", os.WriteFile(installed, []byte("invalid weights"), 0o600))
	payload := filepath.Join(runtime.config.SeedDirectory, "model.gguf")
	testutil.FailErr(t, "damage seed payload", os.WriteFile(payload, []byte("invalid weights"), 0o600))
	if err := runtime.Repair(t.Context()); err == nil {
		t.Fatal("accepted damaged repair seed")
	}
	if runtime.loaded != nil || runtime.config.HostMemory.Snapshot().ReservedBytes != 0 || runtime.config.DeviceMemory.Snapshot().ReservedBytes != 0 {
		t.Fatal("failed repair retained process resources")
	}
	testutil.FailErr(t, "restore seed payload", os.WriteFile(payload, []byte("fixture weights"), 0o600))
	testutil.FailErr(t, "retry repaired seed", runtime.Repair(t.Context()))
}

func TestCanceledRepairLeavesCurrentProcessIntact(t *testing.T) {
	runtime := repairFixture(t)
	previous := runtime.loaded.process
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := runtime.Repair(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled repair: %v", err)
	}
	if runtime.loaded.process != previous {
		t.Fatal("canceled repair replaced current process")
	}
}

func TestMissingSeedDoesNotHideHealthyProcess(t *testing.T) {
	runtime := repairFixture(t)
	previous := runtime.loaded.process
	runtime.config.SeedDirectory = ""
	if err := runtime.Repair(t.Context()); err == nil {
		t.Fatal("repaired without a seed")
	}
	if runtime.loaded.process != previous || runtime.Readiness().State != "ready" {
		t.Fatal("rejected repair changed the healthy runtime")
	}
}

func TestExplicitSeedImportRetriesFailedInstallation(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		t.Run(map[bool]string{false: "valid", true: "retry"}[damaged], func(t *testing.T) {
			runtime := repairFixture(t)
			runtime.unload(t.Context())
			runtime.config.ModelStore = modelstore.New(t.TempDir(), fixtureAuthority{})
			runtime.config.DeviceMemory, _ = inference.NewMemoryBudget(8 << 30)
			runtime.config.PhysicalBytes = 16 << 30
			if err := runtime.Warm(t.Context(), DefaultModelID); err == nil {
				t.Fatal("warm installed a seed without a selection")
			}
			selectSeed := func() {
				done := make(chan struct{})
				testutil.FailErr(t, "request seed import", runtime.StartSelection(api.LocalModelSelectionRequest{Model: DefaultModelID, PackagedSeed: true}, nil, func() { close(done) }))
				<-done
			}
			payload := filepath.Join(runtime.config.SeedDirectory, "model.gguf")
			if damaged {
				testutil.FailErr(t, "damage initial seed", os.WriteFile(payload, []byte("damaged"), 0o600))
				selectSeed()
				if runtime.Readiness().State != "unavailable" || runtime.loaded != nil || runtime.config.HostMemory.Snapshot().ReservedBytes != 0 {
					t.Fatal("initial import failure retained resources or lost repair state")
				}
				testutil.FailErr(t, "restore initial seed", os.WriteFile(payload, []byte("fixture weights"), 0o600))
			}
			selectSeed()
			if runtime.Readiness().State != "idle" || runtime.loaded != nil || runtime.config.ModelStore.Status(DefaultModelID, "vulkan").State != modelstore.StateReady {
				t.Fatal("installation failed to leave the selected revision cold")
			}
		})
	}
}

func TestRepairReusesVerifiedPayloadWhenSeedPayloadIsDamaged(t *testing.T) {
	runtime := repairFixture(t)
	installed := filepath.Join(runtime.loaded.process.lease.Dir, "model.gguf")
	before, err := os.Stat(installed)
	testutil.FailErr(t, "stat installed payload", err)
	seed := filepath.Join(runtime.config.SeedDirectory, "model.gguf")
	testutil.FailErr(t, "damage redundant seed", os.WriteFile(seed, []byte("invalid weights"), 0o600))
	testutil.FailErr(t, "repair with verified payload", runtime.Repair(t.Context()))
	after, err := os.Stat(filepath.Join(runtime.loaded.process.lease.Dir, "model.gguf"))
	testutil.FailErr(t, "stat repaired payload", err)
	if !os.SameFile(before, after) || runtime.Readiness().State != "ready" {
		t.Fatal("repair replaced verified bytes or lost readiness")
	}
	testutil.FailErr(t, "audit reused payload", runtime.loaded.process.lease.Audit(t.Context()))
}

func TestKilledMLXRunnerRequiresOneExplicitRepair(t *testing.T) {
	_, runtime := fixtureProviderBackend(t, "mlx")
	runtime.config.SystemMemory = func() (inference.LiveMemory, error) { return inference.LiveMemory{AvailableBytes: 8 << 30}, nil }
	testutil.FailErr(t, "warm signed revision", runtime.WarmSelected(t.Context()))
	child := runtime.loaded.process
	child.kill()
	<-child.done
	if got := runtime.Readiness(); got.State != "repair_required" || got.Revision != child.lease.Manifest.Revision {
		t.Fatalf("lost interruption: %+v", got)
	}
	if runtime.config.HostMemory.Snapshot().ReservedBytes != 0 || runtime.config.DeviceMemory.Snapshot().ReservedBytes != 0 {
		t.Fatal("interrupted runner retained reservations")
	}
	if err := runtime.WarmSelected(t.Context()); !errors.Is(err, modelstore.ErrInterruptedMLXRuntime) {
		t.Fatalf("automatic restart after interrupted run: %v", err)
	}
	testutil.FailErr(t, "repair installed revision without a seed", runtime.Repair(t.Context()))
	if got := runtime.Readiness(); got.State != "ready" || got.Revision != child.lease.Manifest.Revision {
		t.Fatalf("repair did not restore verified selection: %+v", got)
	}
	runtime.unload(t.Context())
	testutil.FailErr(t, "clean eviction reloads automatically", runtime.WarmSelected(t.Context()))
}

func TestMLXTimeoutRequiresRepairAtActualPhase(t *testing.T) {
	for _, phase := range []string{"load", "decode"} {
		t.Run(phase, func(t *testing.T) {
			_, runtime := fixtureProviderBackend(t, "mlx")
			runtime.config.SystemMemory = func() (inference.LiveMemory, error) { return inference.LiveMemory{AvailableBytes: 8 << 30}, nil }
			method := "load"
			if phase == "decode" {
				method = "advance"
			}
			t.Setenv("PW_NATIVEGEN_STALL_COMMAND", method)
			var err error
			if phase == "load" {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				err = runtime.Warm(ctx, DefaultModelID)
			} else {
				testutil.FailErr(t, "warm fixture", runtime.Warm(t.Context(), DefaultModelID))
				ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
				defer cancel()
				result := progressResult{expected: &progressCursor{processed: 3, prompt: 3}}
				err = runtime.loaded.process.call(ctx, command{Method: "advance", RequestID: 1}, "progress", inference.Foreground, true, &result)
			}
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, modelstore.ErrInterruptedMLXRuntime) || !strings.Contains(err.Error(), "during "+phase) {
				t.Fatalf("timeout error for %s: %v", phase, err)
			}
			if runtime.config.HostMemory.Snapshot().ReservedBytes != 0 || runtime.config.DeviceMemory.Snapshot().ReservedBytes != 0 {
				t.Fatal("timed out process retained memory")
			}
			t.Setenv("PW_NATIVEGEN_STALL_COMMAND", "")
			testutil.FailErr(t, "explicit repair", runtime.Repair(t.Context()))
			if runtime.Readiness().State != "ready" {
				t.Fatalf("repair failed: %+v", runtime.Readiness())
			}
		})
	}
}
func TestShutdownTimeoutMarksOnlyDispatchedMLXWork(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		holdDevice, wantInterrupted bool
	}{
		{name: "occupied_device", holdDevice: true},
		{name: "stalled_native", wantInterrupted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PW_NATIVEGEN_STALL_COMMAND", "shutdown")
			_, runtime := fixtureProviderBackend(t, "mlx")
			runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
				return inference.LiveMemory{AvailableBytes: 8 << 30}, nil
			}
			testutil.FailErr(t, "warm revision", runtime.WarmSelected(t.Context()))
			child := runtime.loaded.process
			if tc.holdDevice {
				permit, err := child.device.Acquire(t.Context(), inference.Work{Owner: "decision", Generation: 1, Step: "predict", Priority: inference.Foreground})
				testutil.FailErr(t, "admit concurrent decision", err)
				defer permit.Complete()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			child.shutdown(ctx)
			artifact, err := runtimeArtifactID(child.lease.Manifest)
			testutil.FailErr(t, "identify revision", err)
			interrupted, err := runtime.config.ModelStore.InterruptedMLXRuntime(artifact)
			testutil.FailErr(t, "read interruption marker", err)
			if interrupted != tc.wantInterrupted || errors.Is(child.exitErr, modelstore.ErrInterruptedMLXRuntime) != tc.wantInterrupted || child.cmd.ProcessState.ExitCode() != -1 {
				t.Fatalf("shutdown queue=%v: interrupted=%v, exit=%v, state=%v", tc.holdDevice, interrupted, child.exitErr, child.cmd.ProcessState)
			}
		})
	}
}
