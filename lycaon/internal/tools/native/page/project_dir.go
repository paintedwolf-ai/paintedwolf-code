package page

import (
	"context"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"os"
	"path/filepath"
	"strings"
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
	if reject := folderAddressReject(err); reject != nil {
		return "", reject
	}
	if err != nil {
		return "", &toolrejection.ToolReject{Code: policycode.CaptureNavigationDenied, Data: map[string]any{
			"reason":                 "project_dir_escape",
			"capture_project_escape": true,
			"path":                   modelPath,
		}}
	}
	if info, statErr := os.Stat(resolved.Abs); statErr != nil || !info.IsDir() {
		return "", &toolrejection.ToolReject{Code: policycode.CaptureProjectDirMissing, Data: map[string]any{"path": modelPath}}
	}
	return resolved.Abs, nil
}

// folderAddressReject keeps the resolver's refusal of a folder that is not
// attached, which names the folders that are.
func folderAddressReject(err error) error {
	reject := toolrejection.AsToolReject(err)
	if reject != nil && (reject.Code == policycode.UnknownRootLabel || reject.Code == policycode.RootNotAttached) {
		return reject
	}
	return nil
}

// resolveCaptureDownloadDir admits only an existing folder the user lets this chat write:
// an attached project folder or an approved write root. Empty keeps downloads denied.
func resolveCaptureDownloadDir(ctx context.Context, tctx tools.ToolContext, modelPath string) (projectpaths.Resolved, error) {
	modelPath = strings.TrimSpace(modelPath)
	if modelPath == "" {
		return projectpaths.Resolved{}, nil
	}
	resolved, err := projectpaths.ResolveWrite(ctx, nil, tctx, modelPath)
	if reject := folderAddressReject(err); reject != nil {
		return projectpaths.Resolved{}, reject
	}
	if err != nil {
		return projectpaths.Resolved{}, &toolrejection.ToolReject{Code: policycode.CaptureDownloadDirDenied, Data: map[string]any{
			"reason": "not_writable", "path": modelPath,
		}}
	}
	if info, statErr := os.Stat(resolved.Abs); statErr != nil || !info.IsDir() {
		return projectpaths.Resolved{}, &toolrejection.ToolReject{Code: policycode.CaptureDownloadDirDenied, Data: map[string]any{
			"reason": "not_a_directory", "path": modelPath,
		}}
	}
	return resolved, nil
}

// downloadRecorder records each saved attachment as a turn mutation before it is created.
func downloadRecorder(ctx context.Context, tctx tools.ToolContext, dir projectpaths.Resolved) func(string) {
	if dir.Abs == "" {
		return nil
	}
	return func(path string) {
		projectpaths.RecordResolvedMutation(ctx, tctx, projectpaths.ChildResolved(tctx, dir, filepath.Base(path)))
	}
}
