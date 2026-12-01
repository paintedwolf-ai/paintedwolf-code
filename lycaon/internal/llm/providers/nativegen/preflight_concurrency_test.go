package nativegen

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The fixture child proves it started while holding the CPU reservation.
func waitForMeasurementRelease(marker string) {
	if os.WriteFile(marker, nil, 0600) != nil {
		os.Exit(4)
	}
	for {
		if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestColdRendererDiscardsCanceledOrSupersededMeasurement(t *testing.T) {
	for _, action := range []string{"cancel", "replace"} {
		t.Run(action, func(t *testing.T) {
			provider, runtime := fixtureProviderBackend(t, "mlx")
			runtime.config.SystemMemory = func() (inference.LiveMemory, error) {
				return inference.LiveMemory{AvailableBytes: 3 << 30}, nil
			}
			marker := filepath.Join(t.TempDir(), "renderer-running")
			t.Setenv("PW_NATIVEGEN_MEASUREMENT_GATE", marker)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan modelcall.RequestBudget, 1)
			go func() {
				done <- provider.RequestBudget(ctx, modelcall.CompletionRequest{
					Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Question"}}, MaxTokens: 2,
				})
			}()
			testutil.WaitFor(t, "start CPU measurement", func() bool {
				_, err := os.Stat(marker)
				return err == nil
			})
			if runtime.config.HostMemory.Snapshot().ReservedBytes != startupHostBytes {
				t.Fatal("renderer ran outside its host reservation")
			}
			want := context.Canceled
			if action == "cancel" {
				cancel()
			} else {
				current, err := runtime.config.ModelStore.Active()
				testutil.FailErr(t, "read active revision", err)
				replacement := current[DefaultModelID+"/mlx"]
				replacement.Revision = "replaced-during-render"
				err = runtime.config.ModelStore.Activate(modelstore.SignedManifest{Manifest: replacement, Signature: "fixture"})
				testutil.FailErr(t, "publish the replacement", err)
				testutil.FailErr(t, "finish the old renderer", os.Remove(marker))
				want = ErrSelectionChanged
			}
			got := <-done
			if !errors.Is(got.Err, want) || got.Exact || runtime.generation != 0 ||
				runtime.prepared != nil || runtime.config.HostMemory.Snapshot().ReservedBytes != 0 {
				t.Fatalf("stale or canceled measurement retained: budget=%+v, generation=%d", got, runtime.generation)
			}
			_, release, err := runtime.acquire(t.Context())
			testutil.FailErr(t, "reuse the released gate", err)
			release()
		})
	}
}
