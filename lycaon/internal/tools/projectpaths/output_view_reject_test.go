package projectpaths_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type syntheticFailingRepairer struct {
	err error
}

func (f syntheticFailingRepairer) VerifyAndRepairView(context.Context, string, string, string) error {
	return f.err
}

func (f syntheticFailingRepairer) CountReleased(context.Context, string, []string) (int, error) {
	return 0, f.err
}

func (f syntheticFailingRepairer) EnsureSessionViews(context.Context, string, string) error {
	return f.err
}

func TestResolveOutputViewRepairFailureNeverLeaksHostPath(t *testing.T) {
	t.Parallel()

	privateHostPath := filepath.Join(t.TempDir(), "private-host-secret-dir", "sessions", "sess-1", "output", "results", "r1", "body.txt")
	outputDir := filepath.Join(t.TempDir(), "session-output")
	if err := os.MkdirAll(filepath.Join(outputDir, "results"), 0o700); err != nil {
		t.Fatalf("mkdir output dir: %v", err)
	}

	cases := []struct {
		name       string
		repairErr  error
		wantReason string
		wantFacts  map[string]any
	}{
		{
			name:       "wrapped_os_path_error",
			repairErr:  fmt.Errorf("%w: %w", outputviews.ErrOutputViewUnavailable, &os.PathError{Op: "open", Path: privateHostPath, Err: os.ErrPermission}),
			wantReason: "unavailable",
		},
		{
			name:       "not_found_with_private_path",
			repairErr:  fmt.Errorf("%w: missing %s", outputviews.ErrOutputViewNotFound, privateHostPath),
			wantReason: "not_found",
		},
		{
			name:       "quota_exceeded_with_private_path",
			repairErr:  fmt.Errorf("%w: %s", outputviews.ErrQuotaExceeded, privateHostPath),
			wantReason: "quota_exceeded",
		},
		{
			name:       "opaque_error_with_private_path",
			repairErr:  fmt.Errorf("rename %s: permission denied", privateHostPath),
			wantReason: "repair_failed",
		},
		{
			name:       "released_with_private_path",
			repairErr:  &outputviews.GoneOutputError{ToolName: "fetch_url", Released: true, Err: fmt.Errorf("%w: %s", outputviews.ErrOutputViewUnavailable, privateHostPath)},
			wantReason: "released",
			wantFacts:  map[string]any{"output_tool": "fetch_url", "output_released": true, "output_live": false},
		},
		{
			name:       "lost_job_output_with_private_path",
			repairErr:  &outputviews.GoneOutputError{ToolName: "command", Live: true, Err: fmt.Errorf("%w: %s", outputviews.ErrOutputViewUnavailable, privateHostPath)},
			wantReason: "unavailable",
			wantFacts:  map[string]any{"output_tool": "command", "output_released": false, "output_live": true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "sess-1"},
				Host: tools.InvocationHost{
					SessionOutputDir:   outputDir,
					SessionOutputViews: syntheticFailingRepairer{err: tc.repairErr},
				},
			}
			_, err := projectpaths.ResolveRead(t.Context(), nil, tctx, "@output/results/r1/body.txt")
			if err == nil {
				t.Fatal("expected rejection on failing repair")
			}
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) {
				t.Fatalf("expected *toolrejection.ToolReject, got %T: %v", err, err)
			}
			if rej.Code != policycode.CommandOutputReadUnavailable {
				t.Fatalf("reject code = %q, want %q", rej.Code, policycode.CommandOutputReadUnavailable)
			}
			if gotPath, _ := rej.Data["path"].(string); gotPath != "@output/results/r1/body.txt" {
				t.Fatalf("reject path = %q, want @output/results/r1/body.txt", gotPath)
			}
			if gotReason, _ := rej.Data["reason"].(string); gotReason != tc.wantReason {
				t.Fatalf("reject reason = %q, want %q", gotReason, tc.wantReason)
			}
			for fact, want := range tc.wantFacts {
				if rej.Data[fact] != want {
					t.Fatalf("reject %s = %v, want %v", fact, rej.Data[fact], want)
				}
			}
			rawJSON, _ := json.Marshal(rej)
			for _, surface := range []string{err.Error(), string(rawJSON)} {
				if strings.Contains(surface, "private-host-secret-dir") || strings.Contains(surface, privateHostPath) {
					t.Fatalf("private host path leaked into public rejection surface: %s", surface)
				}
			}
		})
	}
}
