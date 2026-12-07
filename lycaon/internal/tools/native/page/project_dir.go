package page

import (
	"context"
	"os"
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
		return "", &toolrejection.ToolReject{Code: "CAPTURE_PROJECT_DIR_MISSING", Data: map[string]any{"path": modelPath}}
	}
	resolved, err := projectpaths.ResolveRead(ctx, nil, tctx, modelPath)
	if err != nil {
		return "", &toolrejection.ToolReject{Code: "CAPTURE_NAVIGATION_DENIED", Data: map[string]any{
			"reason":                 "project_dir_escape",
			"capture_project_escape": true,
			"path":                   modelPath,
		}}
	}
	return resolved.Abs, nil
}

// resolveCaptureDownloadDir admits only an existing folder the user lets this chat write:
// an attached project folder or an approved write root. Empty keeps downloads denied.
func resolveCaptureDownloadDir(ctx context.Context, tctx tools.ToolContext, modelPath string) (string, error) {
	modelPath = strings.TrimSpace(modelPath)
	if modelPath == "" {
		return "", nil
	}
	resolved, err := projectpaths.ResolveWrite(ctx, nil, tctx, modelPath)
	if err != nil {
		return "", &toolrejection.ToolReject{Code: "CAPTURE_DOWNLOAD_DIR_DENIED", Data: map[string]any{
			"reason": "not_writable", "path": modelPath,
		}}
	}
	if info, statErr := os.Stat(resolved.Abs); statErr != nil || !info.IsDir() {
		return "", &toolrejection.ToolReject{Code: "CAPTURE_DOWNLOAD_DIR_DENIED", Data: map[string]any{
			"reason": "not_a_directory", "path": modelPath,
		}}
	}
	return resolved.Abs, nil
}
