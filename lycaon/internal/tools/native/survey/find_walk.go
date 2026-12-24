package survey

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type findWalkParams struct {
	ctx                context.Context
	tctx               tools.ToolContext
	root               projectroot.RootRef
	fullRoot           string
	maxDepth           int
	maxResults         int
	offset             int
	nameFilter         sandbox.EntryGlob
	entryType          findEntryType
	resp               *findResponse
	skipped            *int
	matchedTotal       *int
	truncated          *bool
	deeperPathsOmitted *bool
	catalog            *sourcecatalog.Catalog
	scope              sandbox.CompiledReadScope
	// ignore prunes project-ignored entries; nil admits them.
	ignore  sandbox.SurveyScope
	onMatch func(findResult)
}

func (t *FindTool) walkFindTree(p findWalkParams) error {
	if strings.TrimSpace(p.tctx.Source.WorkerBranchRoot) != "" {
		return t.walkFindTreeSurvey(p)
	}
	inventory, err := sourceInventoryForScope(p.ctx, catalogOrProcess(p.catalog), p.tctx.Identity.ProjectID, p.root, p.fullRoot)
	if err != nil {
		return err
	}
	return inventory.walk(p.ctx, func(entry sourcecatalog.Entry) sourcecatalog.WalkStep {
		if !p.admits(entry.Path, entry.IsDir) {
			return sourcecatalog.WalkSkip
		}
		if !admitsCatalogEntry(p.ignore, catalogRelativePath(entry.Path, inventory.base), entry.IsDir) {
			return sourcecatalog.WalkSkip
		}
		if beyondFindDepth(inventory.depth(entry), p.maxDepth) {
			*p.deeperPathsOmitted = true
			return sourcecatalog.WalkSkip
		}
		if entry.IsDir && p.entryType == findTypeFile {
			return sourcecatalog.WalkContinue
		}
		info := catalogFileInfo{entry: entry}
		if t.matchesEntry(entry.Path, p.nameFilter, p.entryType, info) {
			abs := filepath.Join(p.root.Path, filepath.FromSlash(entry.Path))
			p.collect(makeFindResult(p.root.ID, entry.Path, projectpaths.QualifyAbs(p.tctx, p.root, abs), info))
		}
		return sourcecatalog.WalkContinue
	})
}

func (t *FindTool) walkFindTreeSurvey(p findWalkParams) error {
	admit := func(_, abs string, isDir bool) bool { return p.admits(projectroot.ScopeRel(p.root, abs), isDir) }
	return workerBranchOrSurveyWalk(p.ctx, p.tctx, p.fullRoot, sandbox.SurveyOptions{IncludeHidden: true, Admit: admit, Scope: p.ignore},
		func(e sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
			if beyondFindDepth(e.Depth, p.maxDepth) {
				*p.deeperPathsOmitted = true
				if e.IsDir {
					return sandbox.SurveySkipDir, nil
				}
				return sandbox.SurveyContinue, nil
			}
			if e.IsDir && p.entryType == findTypeFile {
				return sandbox.SurveyContinue, nil
			}
			info, err := e.DirEntry.Info()
			if err != nil {
				return sandbox.SurveyContinue, nil
			}
			if t.matchesEntry(projectroot.ScopeRel(p.root, e.Abs), p.nameFilter, p.entryType, info) {
				p.collect(makeFindResult(p.root.ID, projectroot.ScopeRel(p.root, e.Abs), projectpaths.QualifyAbs(p.tctx, p.root, e.Abs), info))
			}
			return sandbox.SurveyContinue, nil
		})
}

// admits prunes directories by the read globs, which do not hide file names, and
// every entry a person's path rule holds.
func (p findWalkParams) admits(rel string, isDir bool) bool {
	if !isDir && (p.scope.Held == nil || !p.scope.Held(rel)) {
		return true
	}
	return p.scope.Filter == nil || p.scope.Filter(rel, isDir)
}

// beyondFindDepth reports an entry past the walk's depth limit; zero is unbounded.
func beyondFindDepth(depth, maxDepth int) bool {
	return maxDepth > 0 && depth > maxDepth
}

// collect counts one match and pages it into the response.
func (p findWalkParams) collect(result findResult) {
	*p.matchedTotal++
	if p.onMatch != nil {
		p.onMatch(result)
		return
	}
	if *p.skipped < p.offset {
		*p.skipped++
		return
	}
	if len(p.resp.Results) >= p.maxResults {
		*p.truncated = true
		return
	}
	p.resp.Results = append(p.resp.Results, result)
}
