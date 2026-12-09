package page

import (
	"context"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"strings"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// resolveCaptureProjectDir resolves paths in the caller's workspace view.
func resolveCaptureProjectDir(ctx context.Context, tctx tools.ToolContext, modelPath string) (string, error) {
	modelPath = strings.TrimSpace(modelPath)
	if modelPath == "" {
		return "", nil
	}
	if len(tctx.Source.Roots) == 0 {
		return "", &toolrejection.ToolReject{Code: policycode.CaptureProjectDirMissing, Data: map[string]any{"path": modelPath}}
	}
	resolved, err := projectpaths.ResolveRead(ctx, nil, tctx, modelPath)
	if err != nil {
		return "", &toolrejection.ToolReject{Code: policycode.CaptureNavigationDenied, Data: map[string]any{
			"reason":                 "project_dir_escape",
			"capture_project_escape": true,
			"path":                   modelPath,
		}}
	}
	return resolved.Abs, nil
}
