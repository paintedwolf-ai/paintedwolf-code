package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// checkStartFilesExist refuses a worker start when a path named in files does
// not exist in the project, naming other chat folders (such as $scratch or
// another attached root) where a file of that name exists.
func checkStartFilesExist(ctx context.Context, deps StartDeps, tctx tools.ToolContext, home project.ProjectScope, task *api.WorkerTask, reviewOf string) error {
	if task == nil || len(task.Files) == 0 || !home.HasRoots || strings.TrimSpace(reviewOf) != "" {
		return nil
	}
	if baseID, err := resolveTaskBaseResultID(ctx, deps, *task); err == nil && baseID != "" {
		return nil
	}
	for _, raw := range task.Files {
		name := strings.TrimSpace(raw)
		if name == "" || strings.HasPrefix(name, workerScratchPrefix) {
			continue
		}
		target, rel, checkedRoot := resolveStartFile(home, name)
		if target == "" {
			continue
		}
		if _, err := os.Stat(target); err == nil {
			continue
		}
		foundIn := findStartFileElsewhere(tctx.Host.SessionScratchDir, home, checkedRoot, rel)
		reason := fmt.Sprintf("%s does not exist in the project", name)
		if len(foundIn) > 0 {
			reason = fmt.Sprintf("%s does not exist in the project; found in %s", name, strings.Join(foundIn, ", "))
		}
		return &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{
				"field":  "files",
				"reason": reason,
				"path":   name,
			},
		}
	}
	return nil
}

func resolveStartFile(home project.ProjectScope, name string) (target, rel, rootPath string) {
	if strings.HasPrefix(name, "@") {
		label, rest, ok := strings.Cut(name[1:], "/")
		if !ok || label == "" || rest == "" {
			return "", "", ""
		}
		for _, r := range home.Roots {
			if strings.EqualFold(strings.TrimSpace(r.Label), label) && strings.TrimSpace(r.Path) != "" {
				clean := filepath.Clean(filepath.FromSlash(rest))
				return filepath.Join(r.Path, clean), clean, r.Path
			}
		}
		return "", "", ""
	}
	if strings.TrimSpace(home.WorkspacePath) == "" {
		return "", "", ""
	}
	clean := filepath.Clean(filepath.FromSlash(name))
	return filepath.Join(home.WorkspacePath, clean), clean, home.WorkspacePath
}

func findStartFileElsewhere(scratchDir string, home project.ProjectScope, checkedRoot, rel string) []string {
	var found []string
	slash := filepath.ToSlash(rel)
	if dir := strings.TrimSpace(scratchDir); dir != "" {
		if _, err := os.Stat(filepath.Join(dir, rel)); err == nil {
			found = append(found, "$scratch ("+workerScratchPrefix+slash+")")
		}
	}
	for _, r := range home.Roots {
		rp := strings.TrimSpace(r.Path)
		if rp == "" || rp == checkedRoot {
			continue
		}
		if _, err := os.Stat(filepath.Join(rp, rel)); err == nil {
			if label := strings.TrimSpace(r.Label); label != "" {
				found = append(found, "@"+label+" (@"+label+"/"+slash+")")
			}
		}
	}
	return found
}
