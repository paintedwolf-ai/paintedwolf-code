package page

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/bundledhint"
	"github.com/lycaon/lycaon/internal/fseffect"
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

// downloadAdmission reviews the attachments of one call as ordinary file changes at
// the paths they are about to take, then records the admitted ones as turn
// mutations. The page suggests the names, so the folder's approval alone never
// covers a path with its own rules.
func downloadAdmission(tctx tools.ToolContext, dir projectpaths.Resolved) browser.AdmitDownloads {
	if dir.Abs == "" {
		return nil
	}
	return func(ctx context.Context, files []browser.DownloadCandidate) []error {
		changes := make([]tools.FileChange, len(files))
		targets := make([]projectpaths.Resolved, len(files))
		for i, file := range files {
			target := projectpaths.ChildResolved(tctx, dir, filepath.Base(file.Path))
			preview := api.ApprovalFileChange{
				Path: target.Abs, Operation: string(api.SourceChangeOpCreate),
				AfterSHA256: file.SHA256, AfterBytes: file.Bytes,
			}
			if !target.External {
				preview.RootID, preview.Path = target.Root.ID, target.ScopeRel
			}
			preview.After, preview.PreviewNote = tools.FileChangeText(file.Content, file.Bytes)
			targets[i] = target
			changes[i] = tools.FileChange{Preview: preview, Path: target.Abs, FoundName: true}
		}
		outcomes := tctx.ReviewSeparateFileChanges(ctx, changes)
		for i, refusal := range outcomes {
			if refusal == nil {
				projectpaths.RecordResolvedMutation(ctx, tctx, targets[i])
			}
		}
		return outcomes
	}
}

// capturedDownload states why an attachment was refused, by the code its refusal
// carries, why it could not be saved, or what is uncertain about one that is saved.
type capturedDownload struct {
	browser.DownloadRecord
	Refusal string `json:"refusal,omitempty"`
	Failure string `json:"failure,omitempty"`
	Hint    string `json:"hint,omitempty"`
}

func capturedDownloads(ctx context.Context, downloads []browser.DownloadRecord) []capturedDownload {
	out := make([]capturedDownload, len(downloads))
	for i, download := range downloads {
		out[i].DownloadRecord = download
		if reject := toolrejection.AsToolReject(download.Refusal); reject != nil {
			out[i].Refusal = reject.Code.String()
		} else if download.Refusal != nil {
			out[i].Refusal = download.Refusal.Error()
		}
		if download.Failure != nil {
			out[i].Failure = download.Failure.Error()
			if download.Path != "" {
				out[i].Hint = bundledhint.Message(ctx, policycode.CaptureDownloadIncomplete.String(), map[string]any{
					"path": download.Path, "detail": download.Failure.Error(),
				})
			}
		} else if published := download.Publication; published.Committed() && !download.Verified {
			out[i].Hint = bundledhint.Message(ctx, policycode.CaptureDownloadUnconfirmed.String(), map[string]any{
				"path": download.Path, "synced": published == fseffect.PublicationDurable,
			})
		}
	}
	return out
}

// refusedDownloadHint says what a refused attachment means for a completed capture.
func refusedDownloadHint(ctx context.Context, downloads []browser.DownloadRecord) string {
	if !slices.ContainsFunc(downloads, func(d browser.DownloadRecord) bool { return d.Refusal != nil }) {
		return ""
	}
	return bundledhint.Message(ctx, policycode.CaptureDownloadRefused.String(), nil)
}
