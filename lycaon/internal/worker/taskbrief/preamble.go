package taskbrief

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

type PreambleData struct {
	TouchPaths     []string
	ScopeMode      string
	ScopePaths     []string
	ScopeAbsent    bool
	LinkedCheckout bool
	// OnlyScratch means every suggested path lies in the worker's own scratch.
	OnlyScratch bool
}

func BuildPreambleData(projectDir string, touchPaths []string, scope *api.TaskScope) PreambleData {
	touchPaths = session.FilterTouchPathsForProject(projectDir, touchPaths)
	data := PreambleData{TouchPaths: touchPaths}
	if scope == nil {
		return data
	}
	norm := scope.Normalized()
	if norm.Mode == api.TaskScopeModeRead && len(norm.Paths) == 0 {
		return data
	}
	data.ScopeMode = string(norm.Mode)
	data.ScopePaths = append([]string(nil), norm.Paths...)
	if norm.Mode == api.TaskScopeModeWrite {
		data.ScopeAbsent = scopeAbsentOnDisk(projectDir, norm.Paths)
		data.LinkedCheckout = gitrepo.ScopeIncludesLinkedCheckout(projectDir, norm.Paths)
		data.OnlyScratch = projectroot.OnlyScratch(norm.Paths)
	}
	return data
}

// scopeAbsentOnDisk reports whether every suggestion is known not to exist in
// the folder. A path elsewhere, a pattern from the top and a folder that cannot
// be read leave that unknown.
func scopeAbsentOnDisk(projectDir string, paths []string) bool {
	if strings.TrimSpace(projectDir) == "" || len(paths) == 0 {
		return false
	}
	folder := []projectroot.RootRef{{Path: projectDir, IsPrimary: true}}
	for _, p := range paths {
		if projectroot.IsFolderAddress(p) {
			return false
		}
		if _, _, session := projectroot.SessionAddress(p); session {
			return false
		}
		abs, _, err := projectroot.ResolveAbs(folder, "", fspath.LiteralPrefix(p))
		if err != nil || projectroot.ScopeRel(folder[0], abs) == "." {
			return false
		}
		if _, err := os.Stat(abs); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func (d PreambleData) empty() bool {
	return len(d.TouchPaths) == 0 && strings.TrimSpace(d.ScopeMode) == ""
}

func PreambleToMap(data PreambleData) map[string]any {
	return map[string]any{
		"touch_paths":     data.TouchPaths,
		"scope_mode":      data.ScopeMode,
		"scope_paths":     data.ScopePaths,
		"scope_absent":    data.ScopeAbsent,
		"linked_checkout": data.LinkedCheckout,
		"only_scratch":    data.OnlyScratch,
	}
}

func RenderPreamble(
	ctx context.Context,
	renderer *prompts.InjectRenderer,
	reader prompts.Reader,
	sessionID string,
	projectDir string,
	touchPaths []string,
	scope *api.TaskScope,
) (string, error) {
	if renderer == nil {
		return "", fmt.Errorf("inject renderer not configured")
	}
	data := BuildPreambleData(projectDir, touchPaths, scope)
	if data.empty() {
		return "", nil
	}
	block, err := anchor.RenderInformWithReader(ctx, anchor.InjectWorkerTaskPreamble, anchor.MatchContext{Surface: "worker", SessionID: sessionID}, renderer, reader, PreambleToMap(data))
	if err != nil {
		return "", err
	}
	block = strings.TrimSpace(block)
	if block == "" {
		return "", nil
	}
	if !strings.Contains(block, guidance.MarkerWorkerTaskPreamble) {
		return "", fmt.Errorf("worker-task-preamble inject missing sentinel %q", guidance.MarkerWorkerTaskPreamble)
	}
	return block, nil
}

func JoinAssignment(preamble, assignment string) string {
	preamble = strings.TrimSpace(preamble)
	assignment = strings.TrimSpace(assignment)
	switch {
	case preamble == "":
		return assignment
	case assignment == "":
		return preamble
	default:
		return preamble + "\n\n" + assignment
	}
}

func BuildPrompt(
	ctx context.Context,
	renderer *prompts.InjectRenderer,
	reader prompts.Reader,
	sessionID string,
	projectDir string,
	touchPaths []string,
	scope *api.TaskScope,
	assignment string,
) (string, error) {
	preamble, err := RenderPreamble(ctx, renderer, reader, sessionID, projectDir, touchPaths, scope)
	if err != nil {
		return "", err
	}
	return JoinAssignment(preamble, assignment), nil
}
