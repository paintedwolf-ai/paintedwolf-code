package sourcerelations

import (
	"context"
	"io/fs"
	"strings"

	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
)

// BindGit registers the Git relations of one visible root, read from the
// checkout the caller works in. A caller whose own checkout is unavailable gets
// an incomplete read, never the project's checkout.
func BindGit(ctx context.Context, readers *recordrelations.Readers, tc tools.ToolContext, root projectroot.RootRef, readable Readable) {
	if readers == nil || root.ID == "" || root.Outside || readable == nil {
		return
	}
	cfg := gitrelations.Config{RootID: root.ID, RootDir: root.Path}
	visible, err := readable(ctx)
	branch, branchErr := tc.SourceBranch(root.ID)
	switch {
	case err != nil || branchErr != nil:
		cfg.ViewUnavailable = true
	case branch.IsWorker() && strings.TrimSpace(tc.Source.WorkerBranchRoot) == "":
		cfg.ViewUnavailable = true
	default:
		dir, err := tools.CallerRootDir(tc, root)
		if err != nil {
			cfg.ViewUnavailable = true
			break
		}
		cfg.RootDir = dir
	}
	cfg.PathVisible = func(rel string) bool {
		return visible != nil && fs.ValidPath(rel) && rel != "." && !strings.Contains(rel, "\\") && visible(rel)
	}
	cfg.DraftPaths = func(ctx context.Context) (map[string]bool, error) {
		docs, ok := tools.ProjectDocuments(tc)
		if !ok {
			return nil, nil
		}
		drafts := map[string]bool{}
		err := docs.VisitUnsavedDocuments(ctx, tc.Identity.ProjectID, branch, root.ID, "", true, func(state tools.EditorDocumentState) error {
			if state.RootID == root.ID && state.ID != "" {
				drafts[state.Path] = true
			}
			return ctx.Err()
		})
		return drafts, err
	}
	gitrelations.NewReader(cfg).Bind(readers)
}
