package repomap

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/sandbox"
)

// ErrWalkStop signals WalkSourceFiles should stop without error (match cap, etc.).
var ErrWalkStop = errors.New("repomap: walk stop")

// SourceWalkOptions configures WalkSourceFiles.
type SourceWalkOptions struct {
	Root         string
	MaxFiles     int
	MaxFileBytes int64
	PathIncluded func(relSlash string, isDir bool) bool
}

// WalkSourceFiles visits files in path order through the shared survey
// boundary, skipping those above MaxFileBytes. Capped reports that MaxFiles
// ended the walk; ErrWalkStop from visit ends it without an error.
func WalkSourceFiles(ctx context.Context, opts SourceWalkOptions, visit func(relSlash, absPath string) error) (capped bool, err error) {
	root := strings.TrimSpace(opts.Root)
	if root == "" {
		return false, fmt.Errorf("repomap: root required")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false, fmt.Errorf("repomap: abs root: %w", err)
	}
	repoRel := func(abs string) string {
		rel, err := filepath.Rel(absRoot, abs)
		if err != nil {
			return filepath.ToSlash(abs)
		}
		return filepath.ToSlash(rel)
	}
	visited := 0
	err = sandbox.SurveyWalk(ctx, absRoot, sandbox.SurveyOptions{
		IncludeHidden: true,
		Admit: func(_, abs string, isDir bool) bool {
			return opts.PathIncluded == nil || opts.PathIncluded(repoRel(abs), isDir)
		},
	}, func(e sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if e.IsDir {
			return sandbox.SurveyContinue, nil
		}
		if visited >= opts.MaxFiles {
			capped = true
			return sandbox.SurveyStop, nil
		}
		info, err := e.DirEntry.Info()
		if err != nil || info.Size() > opts.MaxFileBytes {
			return sandbox.SurveyContinue, nil
		}
		visited++
		if err := visit(repoRel(e.Abs), e.Abs); errors.Is(err, ErrWalkStop) {
			return sandbox.SurveyStop, nil
		} else if err != nil {
			return sandbox.SurveyContinue, err
		}
		return sandbox.SurveyContinue, nil
	})
	return capped, err
}
