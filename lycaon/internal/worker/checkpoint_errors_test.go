package worker

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAllCheckpointSentinelErrorsMapToToolRejectionCode(t *testing.T) {
	typesPath := filepath.Join(configlayout.FindModuleRoot(), "internal", "layeredfs", "checkpoint", "types.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, typesPath, nil, 0)
	testutil.FailErr(t, "parse checkpoint/types.go", err)

	declared := map[string]bool{}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Err") {
					continue
				}
				declared[name.Name] = true
				ident, ok := vs.Type.(*ast.Ident)
				if !ok || ident.Name != "Error" {
					t.Errorf("%s in checkpoint/types.go must have type checkpoint.Error so tool boundaries can classify it by type", name.Name)
				}
			}
		}
	}

	cases := map[string]struct {
		sentinel checkpoint.Error
		wantCode policycode.Code
	}{
		"ErrCheckpointNotFound":            {checkpoint.ErrCheckpointNotFound, policycode.OverlayPromoteCheckpointUnavailable},
		"ErrInvalidManifest":               {checkpoint.ErrInvalidManifest, policycode.OverlayPromoteCheckpointUnavailable},
		"ErrMissingBaseBlob":               {checkpoint.ErrMissingBaseBlob, policycode.OverlayPromoteCheckpointUnavailable},
		"ErrCorruptBlob":                   {checkpoint.ErrCorruptBlob, policycode.OverlayPromoteCheckpointUnavailable},
		"ErrOverlayFileLimitExceeded":      {checkpoint.ErrOverlayFileLimitExceeded, policycode.OverlayPromoteCheckpointUnavailable},
		"ErrOverlayByteLimitExceeded":      {checkpoint.ErrOverlayByteLimitExceeded, policycode.OverlayPromoteCheckpointUnavailable},
		"ErrFlushFailed":                   {checkpoint.ErrFlushFailed, policycode.OverlayPromoteCheckpointUnavailable},
		"ErrRetentionFailed":               {checkpoint.ErrRetentionFailed, policycode.OverlayPromoteCheckpointUnavailable},
		"ErrOwnershipMismatch":             {checkpoint.ErrOwnershipMismatch, policycode.OverlayPromoteCheckpointUnavailable},
		"ErrGenerationMismatch":            {checkpoint.ErrGenerationMismatch, policycode.OverlayPromoteCheckpointUnavailable},
		"ErrStalePreviewTargetChanged":     {checkpoint.ErrStalePreviewTargetChanged, policycode.OverlayPromotePreviewStale},
		"ErrStalePreviewCheckpointChanged": {checkpoint.ErrStalePreviewCheckpointChanged, policycode.OverlayPromotePreviewStale},
		"ErrUnresolvedConflict":            {checkpoint.ErrUnresolvedConflict, policycode.OverlayPromoteResolutionsRequired},
		"ErrCheckpointRefConflict":         {checkpoint.ErrCheckpointRefConflict, policycode.OverlayPromoteGitRefConflict},
		"ErrUnauthorizedGitDir":            {checkpoint.ErrUnauthorizedGitDir, policycode.OverlayPromoteGitDirUnauthorized},
	}

	for name := range declared {
		if _, ok := cases[name]; !ok {
			t.Errorf("checkpoint/types.go declares %s without a mapping entry in checkpoint_errors_test.go", name)
		}
	}
	for name := range cases {
		if !declared[name] {
			t.Errorf("checkpoint_errors_test.go lists %s, which is no longer declared in checkpoint/types.go", name)
		}
	}

	svc := &MergeService{}
	for name, tc := range cases {
		for _, wrap := range []bool{false, true} {
			var input error = tc.sentinel
			label := name
			if wrap {
				input = fmt.Errorf("context: %w", tc.sentinel)
				label += "/wrapped"
			}
			t.Run(label, func(t *testing.T) {
				got := svc.translateCheckpointError(t.Context(), "job-1", input)
				if !errors.Is(got, tc.sentinel) {
					t.Fatalf("translated error lost sentinel %s: %v", name, got)
				}
				tr := toolrejection.AsToolReject(got)
				if tr == nil {
					t.Fatalf("translated error is not a ToolReject: %T %v", got, got)
				}
				if tr.Code != tc.wantCode {
					t.Fatalf("ToolReject.Code = %q, want %q", tr.Code, tc.wantCode)
				}
				ref, ok := guidance.RefusalFromError(got)
				if !ok || ref.Code() != tc.wantCode {
					t.Fatalf("RefusalFromError = (%+v, %v), want code %q", ref, ok, tc.wantCode)
				}
			})
		}
	}

	other := errors.New("unrelated host error")
	if got := svc.translateCheckpointError(t.Context(), "job-1", other); !errors.Is(got, other) || toolrejection.AsToolReject(got) != nil {
		t.Fatalf("non-checkpoint error was rewritten: %v", got)
	}
}

func TestPromoteOverlayReturnsCodedRejectionOnStalePreview(t *testing.T) {
	ctx := t.Context()
	fixture := newPublishedCheckpointWorker(t)
	q, primary, jobID := fixture.queue, fixture.primary, fixture.jobID
	svc := &MergeService{Queue: q, Branches: q.Branches, Store: fixture.promotions, DataDir: t.TempDir()}

	_, err := svc.PreviewForSession(ctx, "parent-cp", jobID, "summary", nil)
	testutil.FailErr(t, "PreviewForSession", err)

	trunkStale := "package app\n\nfunc A() int { return 99 }\n\nfunc B() int { return 2 }\n"
	testutil.FailErr(t, "write stale trunk", os.WriteFile(filepath.Join(primary, "app.go"), []byte(trunkStale), 0o644))

	_, err = svc.PromoteOverlay(ctx, "parent-cp", jobID, api.PromoteOverlayInput{})
	if err == nil {
		t.Fatal("PromoteOverlay succeeded after project target changed")
	}
	if !errors.Is(err, checkpoint.ErrStalePreviewTargetChanged) {
		t.Fatalf("PromoteOverlay err = %v, want ErrStalePreviewTargetChanged", err)
	}
	tr := toolrejection.AsToolReject(err)
	if tr == nil {
		t.Fatalf("PromoteOverlay returned bare text without a ToolReject code: %v", err)
	}
	if tr.Code != policycode.OverlayPromotePreviewStale {
		t.Fatalf("ToolReject.Code = %q, want %q", tr.Code, policycode.OverlayPromotePreviewStale)
	}
	ref, ok := guidance.RefusalFromError(err)
	if !ok || ref.Code() != policycode.OverlayPromotePreviewStale {
		t.Fatalf("RefusalFromError = (%+v, %v), want %q", ref, ok, policycode.OverlayPromotePreviewStale)
	}
}
