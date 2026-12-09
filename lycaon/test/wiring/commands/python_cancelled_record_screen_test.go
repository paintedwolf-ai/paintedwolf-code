package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonevidence"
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
			definition, ok := run.h.ToolRegistry.Definition("python")
			if !ok {
				t.Fatal("missing registered Python tool")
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
			result := runRecordSteps(t, run, recordScript(src))[0]
			select {
			case <-ready:
			default:
				t.Fatal("guest did not finish printing before the stop")
			}
			response := lastPythonResponse(t, run)
			masked := strings.TrimSpace(response.Stdout)
			if response.Stop == nil || response.Stop.Code != policycode.PythonCancelled || response.CleanCompletion || masked == "" || masked == fake || !strings.Contains(response.Stderr, masked) || response.RedactedCount < 2 || strings.Contains(result.Content, fake) {
				var code policycode.Code
				if response.Stop != nil {
					code = response.Stop.Code
				}
				t.Fatalf("cancelled transcript screening failed: clean=%v replacements=%d stop=%s stdout present=%v stderr contains marker=%v source pattern retained=%v", response.CleanCompletion, response.RedactedCount, code, masked != "", strings.Contains(response.Stderr, masked), strings.Contains(result.Content, fake))
			}
			dir := filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts")
			files, err := os.ReadDir(dir)
			testutil.FailErr(t, "enumerate durable receipts", err)
			found := false
			for _, file := range files {
				if file.IsDir() {
					continue
				}
				data, err := os.ReadFile(filepath.Join(dir, file.Name()))
				testutil.FailErr(t, "read durable receipt", err)
				if bytes.Contains(data, []byte(fake)) {
					t.Fatal("durable record retained the synthetic pattern")
				}
				if file.Name() != "executions.jsonl" {
					continue
				}
				for _, line := range bytes.Split(bytes.TrimSpace(data), []byte{'\n'}) {
					var row pythonevidence.ExecutionRecord
					testutil.FailErr(t, "decode durable run record", json.Unmarshal(line, &row))
					if row.ExecutionID == response.ExecutionID && row.Stop != nil && row.Stop.Code == policycode.PythonCancelled && strings.Contains(row.SubmittedSource, masked) {
						found = true
					}
				}
			}
			if !found {
				t.Fatal("missing durable stopped execution with screened source")
			}
		})
	}
}
