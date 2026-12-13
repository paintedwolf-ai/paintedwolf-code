package portablepython

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

type fixedTokenScreener struct {
	token string
}

func (s fixedTokenScreener) ScreenText(in string) (string, int) {
	if s.token == "" || !strings.Contains(in, s.token) {
		return in, 0
	}
	return strings.ReplaceAll(in, s.token, "[REDACTED]"), 1
}

func TestFinalizeResponseScreensOutsidePathsAndOmitsFromJSON(t *testing.T) {
	t.Parallel()

	secret := "sk-live-secret-token-9876543210"
	rawPath := "/outside/" + secret + "/config.yaml"
	digest := sha256.Sum256([]byte(rawPath))

	svc := &Service{
		clock:           pythonruntime.NewSystemClock(),
		runtimeManifest: &pythonruntime.ImageManifest{ImageID: "test-img"},
		screener:        fixedTokenScreener{token: secret},
		inlineBudget:    DefaultInlineBudgetBytes,
	}
	resp := &ToolResponse{
		ExecutionID:     "exec-screen-1",
		ExitCode:        0,
		CleanCompletion: true,
		OutsidePaths: &pythonruntime.OutsidePathSummary{
			Attempts: 2,
			Samples: []pythonruntime.OutsidePathSample{{
				Path:   rawPath,
				PathID: digest,
			}},
		},
	}

	svc.finalizeResponse(context.Background(), ToolRequest{SessionID: "sess-1"}, resp, svc.clock.Now(), nil, nil)

	if resp.OutsidePaths.Empty() {
		t.Fatal("expected outside paths to be preserved")
	}
	gotPath := resp.OutsidePaths.Samples[0].Path
	if strings.Contains(gotPath, secret) {
		t.Fatalf("outside path was not screened: %q", gotPath)
	}
	if gotPath != "/outside/[REDACTED]/config.yaml" {
		t.Fatalf("screened path = %q, want /outside/[REDACTED]/config.yaml", gotPath)
	}
	if resp.OutsidePaths.Samples[0].PathID != digest {
		t.Fatal("screening must preserve PathID digest for cross-run deduplication")
	}
	if resp.RedactedCount < 1 {
		t.Fatalf("RedactedCount = %d, want >= 1", resp.RedactedCount)
	}

	// Verify OutsidePaths is never exposed in JSON tool responses.
	rawJSON, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("json.Marshal(resp): %v", err)
	}
	if strings.Contains(string(rawJSON), "outside") || strings.Contains(string(rawJSON), "config.yaml") {
		t.Fatalf("OutsidePaths leaked into ToolResponse JSON: %s", string(rawJSON))
	}
}

var _ pythonevidence.SecretScreener = fixedTokenScreener{}
