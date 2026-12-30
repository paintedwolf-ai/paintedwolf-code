//go:build darwin && arm64

// Localmodelcalibration exercises the production host and admission path on a designated Mac.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/app/localmodels"
	"github.com/lycaon/lycaon/internal/decide/bialy"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/pkg/api"
)

func main() {
	root := flag.String("fixture", "", "absolute directory containing wrapper, signed bundle, authority, and Metal library")
	window := flag.Int("window", 4096, "window to fill, rounded to 256 tokens")
	bundle := flag.String("bundle", "", "directory with the signed model manifest and its weights")
	model := flag.String("model", "gemma4-12b-paintedwolf", "model ID in the signed bundle")
	flag.Parse()
	if !filepath.IsAbs(*root) || !filepath.IsAbs(*bundle) || *window < 256 || *window > 65536 || *window%256 != 0 {
		log.Fatal("absolute fixture and signed bundle directories and a supported 256-token-aligned window are required")
	}
	if err := run(os.Stdout, *root, *bundle, *model, *window); err != nil {
		log.Fatal(err)
	}
}

func run(report io.Writer, root, bundle, model string, window int) (resultErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()
	memory, err := hostos.Host{}.PhysicalMemory(ctx)
	if err != nil {
		return err
	}
	r, err := localmodels.Build(ctx, localmodels.Options{
		Binary: filepath.Join(root, "observer"), MetalLibrary: filepath.Join(root, "mlx.metallib"),
		Authority: filepath.Join(root, "release-keys.json"), StoreRoot: filepath.Join(root, "store"),
		PhysicalRAM: memory, Decision: bialy.ConfigFromEnvironment(),
	})
	if err != nil {
		return err
	}
	defer r.Resources.Close()
	defer func() { resultErr = errors.Join(resultErr, r.Generation.Close()) }()
	selected, err := r.Store.Selection()
	if err != nil {
		return err
	}
	if selected.Model == "" {
		if err := r.Store.ImportFromBundlePath(ctx, bundle, modelstore.Slot{Model: model, Device: r.Backend}, nil); err != nil {
			return err
		}
	} else if selected.Model != model {
		return fmt.Errorf("fixture already selected %s", selected.Model)
	}
	if err := r.Generation.Close(); err != nil {
		return err
	}
	resources := r.Resources
	device := resources.Decision
	r.Generation = nativegen.NewRuntime(nativegen.RuntimeConfig{
		BinaryPath: filepath.Join(root, "observer"), MetalLibrary: filepath.Join(root, "mlx.metallib"),
		ModelStore: r.Store, Backend: r.Backend, Devices: resources.Devices, PhysicalDevice: device.PhysicalDevice,
		PhysicalBytes: memory, UnifiedMemory: device.UnifiedMemory,
		HostMemory: resources.GenerationHost, DeviceMemory: resources.GenerationDevice,
		DecisionDeviceBytes: device.DeviceBytes, SharedWorkspaceBytes: resources.SharedWorkspaceBytes,
		ContextLimit: window, PrefillChunk: 128,
		SystemMemory: func() (inference.LiveMemory, error) {
			snapshot, err := inference.ReadLiveMemory()
			log.Printf("live_memory=%+v error=%v", snapshot, err)
			return snapshot, err
		},
	})
	const output = 8
	p := nativegen.New("nativegen", nativegen.Options{Runtime: r.Generation})
	request := modelcall.CompletionRequest{Model: model, Messages: []api.Message{{Role: api.MessageRoleUser}}, ToolProtocol: modelcall.ToolProtocolNative, ToolUse: modelcall.ToolUseForbidden, MaxTokens: output, Think: modelcall.ThinkOff}
	wordCount := window - 64
	for range 4 {
		request.Messages[0].Content = strings.Repeat(" sample", wordCount) + "\nWhat is seven plus five? Reply with the number only."
		b := p.RequestBudget(ctx, request)
		if b.Err != nil {
			return b.Err
		}
		total := b.Input + b.Output
		if total <= window && total > window-256 {
			if _, err := fmt.Fprintf(report, "requested window=%d input=%d output=%d\n", window, b.Input, b.Output); err != nil {
				return err
			}
			response, err := p.Complete(ctx, request)
			if err != nil {
				return fmt.Errorf("generation: %w readiness=%+v", err, r.Generation.Readiness())
			}
			if response == nil || strings.TrimSpace(response.Content) != "12" {
				return errors.New("arithmetic control did not return 12")
			}
			if r.Generation.ContextWindow() != window {
				return fmt.Errorf("expected window %d, admitted %d", window, r.Generation.ContextWindow())
			}
			_, err = fmt.Fprintf(report, "admitted window=%d result_chars=%d\n", r.Generation.ContextWindow(), len(response.Content))
			return err
		}
		wordCount += window - 32 - total
		if wordCount < 1 {
			return errors.New("fixture failed to fit")
		}
	}
	return errors.New("fixture never reached requested context")
}
