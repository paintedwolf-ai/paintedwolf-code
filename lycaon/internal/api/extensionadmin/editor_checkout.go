package extensionadmin

import (
	"net/http"
	"net/url"

	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/commandinvoke"
	"github.com/lycaon/lycaon/internal/projectroot"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Both invocation receipts and prompt admission must distinguish the same
// explicit selectors. An omitted selector preserves the original identity.
func editorCheckoutQuery(r *http.Request) string {
	q := r.URL.Query()
	return url.Values{"worktree_id": q["worktree_id"], "checkout_target": q["checkout_target"]}.Encode()
}

// resolveEditorCheckout keeps the chat's tool scope separate from the source
// of the selection. Only the latter supplies the editor revision and preview.
func (s *Execution) resolveEditorCheckout(w http.ResponseWriter, r *http.Request, scope invokeScope, in *commandinvoke.Input) bool {
	chat, ok := requestscope.SessionProjectForChat(s.Store, s.responses, w, r, scope.project, scope.sess.ID)
	if !ok {
		return false
	}
	selected := chat
	if editorCheckoutQuery(r) != "" {
		selected, ok = requestscope.SessionProjectForMutation(s.Store, s.responses, w, r, scope.project)
		if !ok {
			return false
		}
	}
	in.Checkout = selected.Project
	if in.Context.Path == "" {
		return true
	}
	_, root, err := projectroot.ResolveAbs(selected.Project.SourceRoots(), in.Context.RootID, in.Context.Path)
	if err != nil || (in.Context.RootID != "" && in.Context.RootID != root.ID) {
		s.responses.FailReason(w, wire.ApiErrorCodeContributionNotAuthorized, "The selected file is outside this checkout.")
		return false
	}
	in.Context.RootID = root.ID
	branch := selected.Project.BranchForRoot(root.ID)
	if len(selected.Checkouts) != 0 {
		// A linked checkout of another repository in the same project must
		// not silently select the untouched project root.
		matched := false
		for _, checkout := range selected.Checkouts {
			if checkout.SourceBranch() == branch {
				matched = true
				break
			}
		}
		if !matched {
			s.responses.FailReason(w, wire.ApiErrorCodeContributionNotAuthorized, "The selected checkout does not contain this file's folder.")
			return false
		}
	}
	if branch != chat.Project.BranchForRoot(root.ID) {
		in.CrossCheckout = &commandinvoke.CheckoutDifference{
			Selected: checkoutName(selected, root.ID),
			Chat:     checkoutName(chat, root.ID),
		}
	}
	return true
}

func checkoutName(scope requestscope.SessionProject, rootID string) string {
	id, linked := scope.Project.BranchForRoot(rootID).WorktreeID()
	if !linked {
		return "the project checkout"
	}
	if scope.Binding != nil && scope.Binding.WorktreeID == id && scope.Binding.Branch != "" {
		return scope.Binding.Branch
	}
	for _, checkout := range scope.Checkouts {
		if checkout.ID == id && checkout.Branch != "" {
			return checkout.Branch
		}
	}
	return id
}
