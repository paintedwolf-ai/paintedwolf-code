package projectpaths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
)

// AdmitLinkTarget checks the location a stored link text would reach. Missing
// descendants are allowed; every existing link in the path is resolved first.
func AdmitLinkTarget(tctx tools.ToolContext, linkAbs, target string) error {
	roots := make([]string, 0, len(tctx.Source.Roots)+1)
	for _, root := range tctx.Source.Roots {
		roots = append(roots, root.Path)
	}
	if tctx.Host.SessionScratchDir != "" {
		roots = append(roots, tctx.Host.SessionScratchDir)
	}
	return AdmitLinkTargetRoots(linkAbs, target, roots)
}

// AdmitLinkTargetRoots applies the same confinement rule to retained links
// restored by source history, where no tool context remains.
func AdmitLinkTargetRoots(linkAbs, target string, roots []string) error {
	if target == "" {
		return fmt.Errorf("symbolic link target is empty")
	}
	address := target
	if !filepath.IsAbs(address) {
		address = filepath.Dir(linkAbs) + string(filepath.Separator) + address
	}
	resolved, err := fspath.FollowLinks(address, func(string) {})
	if err != nil {
		return err
	}
	for _, root := range roots {
		canonical, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(canonical, resolved)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil
		}
	}
	return &PathError{Code: policycode.SurveyPathEscape, Operand: target, Cause: errors.New("symbolic link target is outside attached roots and session scratch")}
}
