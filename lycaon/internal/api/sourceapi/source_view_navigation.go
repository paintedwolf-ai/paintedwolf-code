package sourceapi

import (
	"net/http"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sourcetree"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A displayed basis supersedes later disclosure intent once. Consecutive
// commands from that same presentation compose on the accepted result.
func (s *Trees) applySourceTreeUpdate(r *http.Request, view *sourceView, request wire.SourceTreeViewUpdate) error {
	var basis *sourcetree.RulesBasis
	if request.BasePresentationID != "" {
		if _, err := uuid.Parse(request.BasePresentationID); err != nil {
			return rejectedSourceIntent("base_presentation_id must be a UUID.")
		}
		if request.Command.Review != nil || request.Command.SelectChat != nil {
			return rejectedSourceIntent("A presentation basis requires a navigation command.")
		}
		presentation, release, err := s.Presentation.acquireBasisPresentation(view, request.BasePresentationID)
		if err != nil {
			return err
		}
		defer release()
		if presentation.summary.Tree == nil {
			return pagedview.ErrRevision
		}
		if request.Command.Toggle != nil || ManualSourceTreeDisclosure(request.Command.Disclose) {
			basis = &sourcetree.RulesBasis{Replace: view.navigation.treeNavigationBasis != request.BasePresentationID}
			for _, entry := range treeDisclosures(presentation.summary.Tree.Intent.Disclosures) {
				basis.Rules.Set(entry.Address, entry.Disclosure)
			}
		}
	}
	if err := s.applySourceTreeCommand(r, view, basis, request.Command); err != nil {
		return err
	}
	// Chat and review refreshes can arrive between clicks on the same frame.
	// Only navigation changes which disclosure rules the next click builds on.
	if basis != nil {
		view.navigation.treeNavigationBasis = request.BasePresentationID
	} else if request.Command.SelectChat == nil && request.Command.Review == nil {
		view.navigation.treeNavigationBasis = ""
	}
	return nil
}

func ManualSourceTreeDisclosure(command *wire.SourceTreeDisclose) bool {
	if command == nil || len(command.Disclosures) == 0 {
		return false
	}
	for _, disclosure := range command.Disclosures {
		if disclosure.Recursive {
			return false
		}
	}
	return true
}
