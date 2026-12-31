package sourceapi

import (
	"context"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/definition"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/symbolsearch"
)

const (
	unsavedTextBytes = 64 << 20
	// A person waits for this answer, and an incomplete one cannot jump.
	declarationsNamedWall = 10 * time.Second
)

func (s *Analysis) unsavedText(ctx context.Context, p *project.Project, rootID string) (definition.Unsaved, error) {
	drafts, err := s.EditorDocuments.DirtyDraftsForRoot(ctx, p.ID, p.BranchForRoot(rootID), rootID, 0, graph.MaxFileBytes, unsavedTextBytes)
	if err != nil {
		return definition.Unsaved{}, err
	}
	out := definition.Unsaved{Text: make(map[string]string, len(drafts.Drafts)), Unread: drafts.OmittedPaths}
	for _, draft := range drafts.Drafts {
		out.Text[draft.Path] = draft.Draft
	}
	return out, nil
}

// declarationsNamed searches one folder for declarations with exactly a name.
func declarationsNamed(p *project.Project, rootID string, includeDependencies bool) definition.NameSearch {
	return func(ctx context.Context, name string, admits func(rootID, path, name string) bool) (symbolsearch.Result, error) {
		request := symbolsearch.Request{
			Query: name, RootIDs: []string{rootID}, Limit: symbolsearch.MaxLimit, CaseSensitive: true, Exact: true,
			Admits: admits, Wall: declarationsNamedWall, VerifyIndexedRevision: indexedRevisionCurrent,
		}
		var cold []sourcecatalog.Root
		if !includeDependencies {
			request.ExcludeDirs = slices.Clone(SearchDependencyPatterns())
			request.IndexedDeclarations = indexedDeclarationsForProject(p.ID, sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience}, request.ExcludeDirs, func(root sourcecatalog.Root) {
				cold = append(cold, root)
			})
		}
		result, err := symbolsearch.Run(ctx, p, request, declarationSearchIn(nil, nil, nil, includeDependencies))
		warmDeclarations(ctx, p.ID, cold)
		return result, err
	}
}
