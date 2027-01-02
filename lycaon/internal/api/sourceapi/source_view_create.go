package sourceapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourcetree"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// maxSourceViewCreateAttempts bounds re-reads while project folders keep changing.
const maxSourceViewCreateAttempts = 3

func (s *Views) HandleCreateSourceView(w http.ResponseWriter, r *http.Request) {
	// The generation precedes the project read, so a view built from folders
	// that change before it is registered is rebuilt rather than retained.
	projectID := strings.TrimSpace(chi.URLParam(r, "id"))
	generation := s.sourceViewRegistry().projectGeneration(projectID)
	p, ok := requestscope.ProjectByURLID(s.ProjectRegistry, s.responses, w, r)
	if !ok {
		return
	}
	var request wire.SourceViewCreate
	if err := httpio.DecodeSourceJSON(w, r, &request); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	for attempt := 1; ; attempt++ {
		if s.createSourceView(w, r, p, request, generation, attempt == maxSourceViewCreateAttempts) {
			return
		}
		generation = s.sourceViewRegistry().projectGeneration(projectID)
		if p, ok = requestscope.ProjectByURLID(s.ProjectRegistry, s.responses, w, r); !ok {
			return
		}
	}
}

// createSourceView answers the request, or reports false when the project's
// folders changed while the view was built and the caller should retry.
func (s *Views) createSourceView(w http.ResponseWriter, r *http.Request, p *project.Project, request wire.SourceViewCreate, generation uint64, final bool) bool {
	if err := validateSourceViewCreate(p, request); err != nil {
		s.writeSourceViewError(w, r, err)
		return true
	}
	baseProject := p
	operationID, clientID, sessionID, worktreeIDs := sourceViewCreateIdentity(request)
	scoped, err := requestscope.ResolveSessionProjectWithWorktrees(s.SessionQueries, r.Context(), baseProject, sessionID, worktreeIDs)
	if err != nil {
		s.writeSourceViewError(w, r, err)
		return true
	}
	p = scoped.Project
	scope := pagedview.Scope{Person: requestscope.Caller(r).ID, Project: p.ID}
	var locations chatLocationProjection
	var workers workerWorkspaceProjection
	var knownDisclosures, pendingDisclosures []wire.SourceTreeDisclosure
	if request.Tree != nil {
		locations, workers, err = s.Trees.readTreeChat(r.Context(), scope, p, request.Tree.Intent.ChatID, request.Tree.Intent.IncludeWorkers)
		if err == nil {
			if request.Tree.Intent.ChatID == "" {
				err = validateDisclosureRoots(p, locations.roots, workers.tree, request.Tree.Intent.Disclosures)
				knownDisclosures = request.Tree.Intent.Disclosures
			} else {
				knownDisclosures, pendingDisclosures, err = partitionChatDisclosures(rootIDsOfProject(p), locations.roots, workers.tree, request.Tree.Intent.Disclosures)
			}
		}
		if err != nil {
			s.writeSourceViewError(w, r, err)
			return true
		}
	}
	if request.Tree != nil && request.Tree.WorkspaceID != p.WorkspaceID() {
		s.Workspace.writeSourceWorkspaceMismatch(w, request.Tree.WorkspaceID, p.WorkspaceID())
		return true
	}
	canonical, err := json.Marshal(request)
	if err != nil {
		s.writeSourceViewError(w, r, err)
		return true
	}
	key := sourceViewCreateKey{scope: scope, client: clientID, operation: operationID}
	//nolint:contextcheck // Accepted views follow server shutdown and explicit release, not request cancellation.
	view, release, created, err := s.sourceViewRegistry().create(r.Context(), key, canonical, generation, func() *sourceView {
		if request.Tree != nil {
			treeReq := *request.Tree
			treeReq.Intent.Disclosures = knownDisclosures
			v := s.Trees.newTreeView(scope, p, treeReq, locations, workers)
			v.navigation.pendingSavedDisclosures = pendingDisclosures
			return v
		}
		return s.ComparisonViews.newComparisonView(scope, p, *request.Comparison)
	})
	if errors.Is(err, errSourceViewProjectChanged) && !final {
		return false
	}
	if err != nil {
		s.writeSourceViewError(w, r, err)
		return true
	}
	// The preparation pin protects accepted-state construction.
	viewProject, err := s.sourceViewProject(r.Context(), baseProject, view)
	if err != nil {
		if created {
			view.cancel()
			s.sourceViewRegistry().registry.Release(scope, view.id)
		}
		release()
		s.writeSourceViewError(w, r, err)
		return true
	}
	snapshot, snapshotErr := view.snapshot(r.Context())
	if created {
		if view.navigation.tree != nil {
			s.Trees.prepareTreeView(view, release)
		} else {
			s.ComparisonViews.prepareComparisonView(view, viewProject, release)
		}
	} else {
		release()
	}
	if snapshotErr != nil {
		s.writeSourceViewError(w, r, snapshotErr)
		return true
	}
	w.Header().Set("Location", SourceViewURL(p.ID, view.id))
	httpio.WriteJSON(w, http.StatusCreated, snapshot)
	return true
}

func SourceViewURL(projectID, viewID string) string {
	return "/v1/projects/" + projectID + "/source/views/" + viewID
}

func sourceViewCreateIdentity(request wire.SourceViewCreate) (string, string, string, []string) {
	if request.Tree != nil {
		return request.Tree.OperationID, request.Tree.ClientID, request.Tree.SessionID, request.Tree.WorktreeIds
	}
	worktreeIDs := request.Comparison.WorktreeIds
	if len(worktreeIDs) == 0 && request.Comparison.Source.Current != nil && request.Comparison.Source.Current.WorktreeID != "" {
		worktreeIDs = []string{request.Comparison.Source.Current.WorktreeID}
	}
	return request.Comparison.OperationID, request.Comparison.ClientID, request.Comparison.SessionID, worktreeIDs
}

func rejectedSourceIntent(message string) error {
	return &comparisonFailure{wire.ApiErrorCodeInvalidRequest, message}
}

func validateSourceViewCreate(p *project.Project, request wire.SourceViewCreate) error {
	if err := request.Validate(); err != nil {
		return rejectedSourceIntent(err.Error())
	}
	id, client, session, worktreeIDs := sourceViewCreateIdentity(request)
	if _, err := uuid.Parse(id); err != nil {
		return rejectedSourceIntent("operation_id must be a UUID.")
	}
	if strings.TrimSpace(client) == "" || len(client) > 256 {
		return rejectedSourceIntent("client_id must contain between 1 and 256 bytes.")
	}
	if session != "" {
		if _, err := uuid.Parse(session); err != nil {
			return rejectedSourceIntent("session_id must be a UUID.")
		}
	}
	for _, wtID := range worktreeIDs {
		if _, err := uuid.Parse(strings.TrimSpace(wtID)); err != nil {
			return rejectedSourceIntent("worktree_id must be a UUID.")
		}
	}
	if request.Tree != nil {
		if request.Tree.WorkspaceID == "" {
			return rejectedSourceIntent("workspace_id is required.")
		}
		if err := validateDisclosuresSyntax(request.Tree.Intent.Disclosures); err != nil {
			return err
		}
		return validateTreeReview(request.Tree.Intent.Review)
	}
	if err := request.Comparison.Source.Validate(); err != nil {
		return rejectedSourceIntent(err.Error())
	}
	if source := request.Comparison.Source.Current; source != nil {
		if source.FileID != "" {
			if uuid.Validate(source.FileID) != nil || source.RootID != "" || source.Path != "" {
				return rejectedSourceIntent("Use file_id alone to address the file by its ID.")
			}
		} else if err := validateSourceTreeAddress(p, wire.SourceTreeAddress{RootID: source.RootID, Path: source.Path}); err != nil {
			return err
		}
		if source.DecodeAs != "" && source.DecodeAs != "utf-16le" && source.DecodeAs != "utf-16be" {
			return rejectedSourceIntent("Unsupported source encoding.")
		}
	}
	return validateSourceComparisonIntent(request.Comparison.Intent)
}

func validateDisclosuresSyntax(disclosures []wire.SourceTreeDisclosure) error {
	if len(disclosures) > 2048 {
		return pagedview.ErrBudget
	}
	for _, disclosure := range disclosures {
		if disclosure.Address.WorkspaceKey != "" {
			if _, err := uuid.Parse(disclosure.Address.WorkspaceKey); err != nil {
				return rejectedSourceIntent("A disclosure workspace_key must be a UUID.")
			}
		}
		if _, err := uuid.Parse(disclosure.Address.RootID); err != nil {
			return rejectedSourceIntent("A disclosure root_id must be a UUID.")
		}
		if err := validateSourcePath(disclosure.Address.Path); err != nil {
			return err
		}
	}
	return nil
}

func rootIDsOfProject(p *project.Project) []string {
	ids := make([]string, len(p.Roots))
	for i, root := range p.Roots {
		ids[i] = root.ID
	}
	return ids
}

func partitionChatDisclosures(projectRootIDs []string, outside []sourcetree.Root, workers []sourcetree.WorkerWorkspace, disclosures []wire.SourceTreeDisclosure) (known, pending []wire.SourceTreeDisclosure, err error) {
	if len(disclosures) == 0 {
		return nil, nil, nil
	}
	roots := make(map[string]bool, len(projectRootIDs)+len(outside))
	for _, id := range projectRootIDs {
		roots[id] = true
	}
	for _, root := range outside {
		roots[root.ID] = true
	}
	workerRoots := make(map[string]map[string]bool, len(workers))
	for _, ws := range workers {
		allowed := map[string]bool{ws.WorkspaceKey: true}
		for _, r := range ws.Roots {
			allowed[r.CapturedRootID] = true
		}
		workerRoots[ws.WorkspaceKey] = allowed
	}
	for _, disclosure := range disclosures {
		if disclosure.Address.WorkspaceKey != "" {
			if disclosure.Address.RootID == disclosure.Address.WorkspaceKey && disclosure.Address.Path != "." {
				return nil, nil, sourcetree.ErrAddress
			}
			if allowed, ok := workerRoots[disclosure.Address.WorkspaceKey]; ok && allowed[disclosure.Address.RootID] {
				known = append(known, disclosure)
			} else {
				pending = append(pending, disclosure)
			}
			continue
		}
		if roots[disclosure.Address.RootID] {
			known = append(known, disclosure)
		} else {
			pending = append(pending, disclosure)
		}
	}
	return known, pending, nil
}

func validateDisclosureRoots(p *project.Project, outside []sourcetree.Root, workers []sourcetree.WorkerWorkspace, disclosures []wire.SourceTreeDisclosure) error {
	roots := make(map[string]bool, len(p.Roots)+len(outside))
	for _, root := range p.Roots {
		roots[root.ID] = true
	}
	for _, root := range outside {
		roots[root.ID] = true
	}
	workerRoots := make(map[string]map[string]bool, len(workers))
	for _, ws := range workers {
		allowed := map[string]bool{ws.WorkspaceKey: true}
		for _, r := range ws.Roots {
			allowed[r.CapturedRootID] = true
		}
		workerRoots[ws.WorkspaceKey] = allowed
	}
	for _, disclosure := range disclosures {
		if disclosure.Address.WorkspaceKey != "" {
			allowed, ok := workerRoots[disclosure.Address.WorkspaceKey]
			if !ok || !allowed[disclosure.Address.RootID] {
				return sourcetree.ErrUnknownRoot
			}
			if disclosure.Address.RootID == disclosure.Address.WorkspaceKey && disclosure.Address.Path != "." {
				return sourcetree.ErrAddress
			}
			continue
		}
		if !roots[disclosure.Address.RootID] {
			return sourcetree.ErrUnknownRoot
		}
	}
	return nil
}

func validateSourceTreeAddress(p *project.Project, address wire.SourceTreeAddress) error {
	if err := validateSourcePath(address.Path); err != nil {
		return err
	}
	for _, root := range p.Roots {
		if root.ID == address.RootID {
			return nil
		}
	}
	return sourcetree.ErrUnknownRoot
}

func validateSourcePath(path string) error {
	if path == "" || len(path) > 65536 || strings.ContainsAny(path, "\\\x00") || strings.HasPrefix(path, "/") {
		return pagedview.ErrRange
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".." || part == "" || part == "." && path != "." {
			return pagedview.ErrRange
		}
	}
	return nil
}

func validateSourceComparisonIntent(intent wire.SourceComparisonIntent) error {
	if !slices.Contains(wire.AllSourceComparisonDisplayModeValues(), intent.Mode) {
		return rejectedSourceIntent("Unknown comparison display mode.")
	}
	if len(intent.Expanded) > 2048 {
		return pagedview.ErrBudget
	}
	for _, fold := range intent.Expanded {
		if fold.Start < 0 || fold.End <= fold.Start {
			return pagedview.ErrRange
		}
	}
	return nil
}
