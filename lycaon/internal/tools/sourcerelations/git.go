package sourcerelations

import (
	"context"
	"io/fs"
	"strings"

	"github.com/lycaon/lycaon/internal/filerelations"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/tools"
)

// BindGit registers the Git relations of one visible root, read from the
// checkout the caller works in. A caller whose own checkout is unavailable gets
// an incomplete read, never the project's checkout.
func BindGit(ctx context.Context, readers *recordrelations.Readers, tc tools.ToolContext, root projectroot.RootRef, readable Readable) {
	if readers == nil || root.ID == "" || root.Outside || readable == nil {
		return
	}
	at := callerCheckout(ctx, tc, root, readable)
	cfg := gitrelations.Config{RootID: root.ID, RootDir: at.dir, ViewUnavailable: at.unavailable, PathVisible: at.visible}
	cfg.DraftPaths = func(ctx context.Context) (map[string]bool, error) {
		docs, ok := tools.ProjectDocuments(tc)
		if !ok {
			return nil, nil
		}
		drafts := map[string]bool{}
		err := docs.VisitUnsavedDocuments(ctx, tc.Identity.ProjectID, at.branch, root.ID, "", true, func(state tools.EditorDocumentState) error {
			if state.RootID == root.ID && state.ID != "" {
				drafts[state.Path] = true
			}
			return ctx.Err()
		})
		return drafts, err
	}
	gitrelations.NewReader(cfg).Bind(readers)
}

// BindFiles registers observed_files for one visible root, read from the
// checkout the caller works in, as BindGit does.
func BindFiles(ctx context.Context, readers *recordrelations.Readers, tc tools.ToolContext, root projectroot.RootRef, readable Readable) {
	if readers == nil || root.ID == "" || root.Outside || readable == nil {
		return
	}
	at := callerCheckout(ctx, tc, root, readable)
	filerelations.Bind(readers, filerelations.Config{RootID: root.ID, RootDir: at.dir, Unavailable: at.unavailable, Visible: at.visible})
}

// checkout is the folder in which a caller sees one root.
type checkout struct {
	dir         string
	branch      sourcebranch.ID
	visible     func(string) bool
	unavailable bool
}

func callerCheckout(ctx context.Context, tc tools.ToolContext, root projectroot.RootRef, readable Readable) checkout {
	at := checkout{dir: root.Path}
	readablePath, err := readable(ctx)
	branch, branchErr := tc.SourceBranch(root.ID)
	at.branch = branch
	switch {
	case err != nil || branchErr != nil:
		at.unavailable = true
	case branch.IsWorker() && strings.TrimSpace(tc.Source.WorkerBranchRoot) == "":
		at.unavailable = true
	default:
		dir, err := tools.CallerRootDir(tc, root)
		if err != nil {
			at.unavailable = true
			break
		}
		at.dir = dir
	}
	at.visible = func(rel string) bool {
		return readablePath != nil && fs.ValidPath(rel) && rel != "." && !strings.Contains(rel, "\\") && readablePath(rel)
	}
	return at
}
