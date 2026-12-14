package commands

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestPythonCancelledRecordsKeepPatternScreen(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			run, _ := newSecretSinkRun(t)
			requirePythonHTTPRuntime(t, run)
			ready := make(chan struct{})
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent); close(ready) }))
			defer receiver.Close()
			grantPythonReceiver(t, run, receiver)
			// Restrict the registered host tool's context while the enclosing turn
			// stays live to settle the result in its actual tool transcript.
			definition, ok := run.h.ToolRegistry.Definition("command")
			if !ok {
				t.Fatal("missing registered command tool")
			}
			handler := definition.Handler
			definition.Handler = func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				var stop context.CancelFunc
				if mode == "deadline" {
					ctx, stop = context.WithTimeout(ctx, 12*time.Second)
				} else {
					ctx, stop = context.WithCancel(ctx)
					go func() {
						select {
						case <-ctx.Done():
						case <-ready:
							// Allow the guest to return from the completed rendezvous request.
							select {
							case <-ctx.Done():
							case <-time.After(500 * time.Millisecond):
								stop()
							}
						}
					}()
				}
				defer stop()
				return handler(ctx, args, tc)
			}
			testutil.FailErr(t, "scope the Python tool context", run.h.ToolRegistry.RegisterDefinition(definition))
			fake := "ghp_" + strings.ReplaceAll(uuid.NewString(), "-", "") + "TEST"
			src := fmt.Sprintf("import requests, sys, time\nlabel = %q\nprint(label, flush=True)\nprint(label, file=sys.stderr, flush=True)\nrequests.get(%q)\ntime.sleep(30)", fake, receiver.URL)
			result := runRecordSteps(t, run, pythonCall(src))[0]
			select {
			case <-ready:
			default:
				t.Fatal("guest did not finish printing before the stop")
			}
			responseProgram, response := lastPythonStage(t, run)
			masked := strings.TrimSpace(responseProgram.Stdout)
			if response.Stop == nil || response.Stop.Code != pythonruntime.StopCancelled || response.CleanCompletion || masked == "" || masked == fake || !strings.Contains(responseProgram.Stderr, masked) || strings.Contains(result.Content, fake) {
				code := pythonruntime.StopCode("")
				if response.Stop != nil {
					code = response.Stop.Code
				}
				t.Fatalf("cancelled transcript screening failed: clean=%v stop=%s stdout present=%v stderr contains marker=%v source pattern retained=%v", response.CleanCompletion, code, masked != "", strings.Contains(responseProgram.Stderr, masked), strings.Contains(result.Content, fake))
			}
			dir := filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts")
			files, err := os.ReadDir(dir)
			testutil.FailErr(t, "enumerate durable receipts", err)
			if !strings.Contains(response.SubmittedSource, masked) {
				t.Fatal("durable stopped execution missing screened source")
			}
			for _, file := range files {
				if file.IsDir() {
					continue
				}
				data, err := os.ReadFile(filepath.Join(dir, file.Name()))
				testutil.FailErr(t, "read durable receipt", err)
				if bytes.Contains(data, []byte(fake)) {
					t.Fatal("durable record retained the synthetic pattern")
				}
			}
		})
	}
}
