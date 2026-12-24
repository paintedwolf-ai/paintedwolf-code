package page

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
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

// resolveCaptureDownloadDir admits only an existing folder the user lets this chat write:
// an attached project folder or an approved write root. Empty keeps downloads denied.
func resolveCaptureDownloadDir(ctx context.Context, tctx tools.ToolContext, modelPath string) (projectpaths.Resolved, error) {
	modelPath = strings.TrimSpace(modelPath)
	if modelPath == "" {
		return projectpaths.Resolved{}, nil
	}
	resolved, err := projectpaths.ResolveWrite(ctx, nil, tctx, modelPath)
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

// downloadAdmission reviews each attachment as an ordinary file change at the path
// it is about to take, then records it as a turn mutation. The page suggests the
// name, so the folder's approval alone never covers a path with its own rules.
func downloadAdmission(tctx tools.ToolContext, dir projectpaths.Resolved) browser.AdmitDownload {
	if dir.Abs == "" {
		return nil
	}
	return func(ctx context.Context, file browser.DownloadCandidate) error {
		target := projectpaths.ChildResolved(tctx, dir, filepath.Base(file.Path))
		preview := api.ApprovalFileChange{
			Path: target.Abs, Operation: string(api.SourceChangeOpCreate),
			AfterSHA256: file.SHA256, AfterBytes: file.Bytes,
		}
		if !target.External {
			preview.RootID, preview.Path = target.Root.ID, target.ScopeRel
		}
		preview.After, preview.PreviewNote = tools.FileChangeText(file.Content, file.Bytes)
		if err := tctx.ReviewFileChanges(ctx, tools.FileChange{Preview: preview, Path: target.Abs, Folder: dir.Abs}); err != nil {
			return err
		}
		projectpaths.RecordResolvedMutation(ctx, tctx, target)
		return nil
	}
}

// refusedDownload returns why the first attachment left out of the destination
// was refused, so the call reports the refusal beside the capture.
func refusedDownload(downloads []browser.DownloadRecord) error {
	for _, download := range downloads {
		if download.Refusal != nil {
			return download.Refusal
		}
	}
	return nil
}
