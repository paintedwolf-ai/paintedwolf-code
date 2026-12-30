package projectcontrol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// RootDependentWorker is an unsettled worker job bound to a folder root.
type RootDependentWorker struct {
	JobID     string           `json:"job_id"`
	SessionID string           `json:"session_id"`
	AgentType string           `json:"agent_type,omitempty"`
	Status    api.WorkerStatus `json:"status"`
}

// RootDependentOverlay is a settled worker's open change to a root: its merge is
// in flight, whatever became of the worker.
type RootDependentOverlay struct {
	OverlayID string `json:"overlay_id"`
	JobID     string `json:"job_id"`
	// WorkerStatus is how the worker ended.
	WorkerStatus api.WorkerStatus `json:"worker_status"`
	// SessionID is empty once the chat is deleted.
	SessionID string `json:"session_id"`
	// MergedFiles names what an interrupted merge changed and cannot restore.
	MergedFiles []string `json:"merged_files,omitempty"`
}

// RootDependentSession is a busy coordinator session bound to a root mid-turn.
type RootDependentSession struct {
	SessionID string            `json:"session_id"`
	Status    api.SessionStatus `json:"status"`
}

// RootDependentDocument is an open or unsaved editor document under a project root.
type RootDependentDocument struct {
	DocumentID string `json:"document_id"`
	Path       string `json:"path"`
}

// RootDependentBackgroundProcess is a live background command whose working directory is within a folder root.
type RootDependentBackgroundProcess struct {
	Handle          string   `json:"handle"`
	ProcessID       string   `json:"process_id"`
	SessionID       string   `json:"session_id"`
	SessionTitle    string   `json:"session_title,omitempty"`
	SessionArchived bool     `json:"session_archived,omitempty"`
	Command         string   `json:"command,omitempty"`
	RootID          string   `json:"root_id,omitempty"`
	WorkingDir      string   `json:"working_dir,omitempty"`
	Cwd             string   `json:"cwd"`
	Ports           []string `json:"ports,omitempty"`
}

// RootDependents inventories project-scoped sandbox-bound work that breaks when a folder vanishes.
type RootDependents struct {
	Workers             []RootDependentWorker            `json:"workers"`
	Overlays            []RootDependentOverlay           `json:"overlays"`
	Sessions            []RootDependentSession           `json:"sessions"`
	Documents           []RootDependentDocument          `json:"documents"`
	BackgroundProcesses []RootDependentBackgroundProcess `json:"background_processes"`
}

// use is one kind of dependent. Each of them holds up the removal of a folder.
type use struct {
	count int
	// wait names the kind to a save that waits for it; none does not hold one up.
	wait project.PromotionWait
	// holdsFolderList is set when the folders of the project must not be added to,
	// renamed or reordered under it.
	holdsFolderList bool
}

// uses is the one list of the kinds, the most telling one first.
func (d RootDependents) uses() []use {
	return []use{
		{count: len(d.Sessions), wait: project.PromotionWaitChat, holdsFolderList: true},
		{count: len(d.Workers), wait: project.PromotionWaitWorker, holdsFolderList: true},
		{count: len(d.Overlays), wait: project.PromotionWaitChanges, holdsFolderList: true},
		// A command works in one folder, which stays where it is when the list changes.
		{count: len(d.BackgroundProcesses), wait: project.PromotionWaitCommand},
		// A document belongs to the folder's identity, not to its place, and keeps
		// its unsaved text when the folder moves.
		{count: len(d.Documents)},
	}
}

// HasAny reports whether anything here breaks when a folder is removed.
func (d RootDependents) HasAny() bool {
	return slices.ContainsFunc(d.uses(), func(u use) bool { return u.count > 0 })
}

// HoldsFolderList reports whether the project's list of folders must stay as it is.
func (d RootDependents) HoldsFolderList() bool {
	return slices.ContainsFunc(d.uses(), func(u use) bool { return u.count > 0 && u.holdsFolderList })
}

// waitsFor names the first use that a save has to wait for.
func (d RootDependents) waitsFor() project.PromotionWait {
	for _, u := range d.uses() {
		if u.count > 0 && u.wait != project.PromotionWaitNone {
			return u.wait
		}
	}
	return project.PromotionWaitNone
}

// Digest returns a canonical SHA-256 hex digest over the reviewed identities of
// every dependent category so a forced detach can verify the live dependent set
// under admission still matches what the caller confirmed.
func (d RootDependents) Digest() (string, error) {
	canonical := struct {
		Workers             []string `json:"workers"`
		Overlays            []string `json:"overlays"`
		Sessions            []string `json:"sessions"`
		Documents           []string `json:"documents"`
		BackgroundProcesses []string `json:"background_processes"`
	}{
		Workers:   uniqueSortedStrings(len(d.Workers), func(i int) string { return d.Workers[i].JobID }),
		Overlays:  uniqueSortedStrings(len(d.Overlays), func(i int) string { return d.Overlays[i].OverlayID + "\x00" + d.Overlays[i].JobID }),
		Sessions:  uniqueSortedStrings(len(d.Sessions), func(i int) string { return d.Sessions[i].SessionID }),
		Documents: uniqueSortedStrings(len(d.Documents), func(i int) string { return d.Documents[i].DocumentID + "\x00" + d.Documents[i].Path }),
		BackgroundProcesses: uniqueSortedStrings(len(d.BackgroundProcesses), func(i int) string {
			p := d.BackgroundProcesses[i]
			processID := p.ProcessID
			if processID == "" {
				processID = p.Handle
			}
			return p.SessionID + "\x00" + processID
		}),
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("marshal root dependents digest: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func uniqueSortedStrings(n int, item func(int) string) []string {
	if n == 0 {
		return []string{}
	}
	out := make([]string, 0, n)
	for i := range n {
		out = append(out, item(i))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// OverlaysOf counts the open changes whose worker ended with status.
func (d RootDependents) OverlaysOf(status api.WorkerStatus) int {
	count := 0
	for _, change := range d.Overlays {
		if change.WorkerStatus == status {
			count++
		}
	}
	return count
}

// MergedFiles names the files that interrupted merges of the open changes leave
// changed.
func (d RootDependents) MergedFiles() []string { return mergedFiles(d.Overlays) }

func mergedFiles(changes []RootDependentOverlay) []string {
	var files []string
	for _, change := range changes {
		files = append(files, change.MergedFiles...)
	}
	return append([]string{}, idset.UnionSorted(files)...)
}

// Details returns the enumerated dependents for structured root_busy rejects.
func (d RootDependents) Details() map[string]any {
	workers := make([]map[string]any, 0, len(d.Workers))
	for _, w := range d.Workers {
		workers = append(workers, map[string]any{
			"job_id":     w.JobID,
			"session_id": w.SessionID,
			"agent_type": w.AgentType,
			"status":     string(w.Status),
		})
	}
	overlays := make([]map[string]any, 0, len(d.Overlays))
	for _, o := range d.Overlays {
		overlays = append(overlays, map[string]any{
			"overlay_id":    o.OverlayID,
			"job_id":        o.JobID,
			"worker_status": string(o.WorkerStatus),
			"session_id":    o.SessionID,
		})
	}
	sessions := make([]map[string]any, 0, len(d.Sessions))
	for _, s := range d.Sessions {
		sessions = append(sessions, map[string]any{
			"session_id": s.SessionID,
			"status":     string(s.Status),
		})
	}
	documents := make([]map[string]any, 0, len(d.Documents))
	for _, d := range d.Documents {
		documents = append(documents, map[string]any{
			"document_id": d.DocumentID,
			"path":        d.Path,
		})
	}
	backgroundProcesses := make([]map[string]any, 0, len(d.BackgroundProcesses))
	for _, p := range d.BackgroundProcesses {
		processID := p.ProcessID
		if processID == "" {
			processID = p.Handle
		}
		entry := map[string]any{
			"handle":           p.Handle,
			"process_id":       processID,
			"session_id":       p.SessionID,
			"session_title":    p.SessionTitle,
			"session_archived": p.SessionArchived,
			"command":          p.Command,
			"root_id":          p.RootID,
			"working_dir":      p.WorkingDir,
			"cwd":              p.Cwd,
		}
		if len(p.Ports) > 0 {
			entry["ports"] = append([]string(nil), p.Ports...)
		}
		backgroundProcesses = append(backgroundProcesses, entry)
	}
	digest, err := d.Digest()
	if err != nil {
		digest = ""
	}
	return map[string]any{
		"dependents_digest":    digest,
		"workers":              workers,
		"overlays":             overlays,
		"sessions":             sessions,
		"documents":            documents,
		"background_processes": backgroundProcesses,
		"merged_files":         d.MergedFiles(),
	}
}

// RootDependents returns sandbox-bound work that would break if rootID were removed.
func (m *Service) RootDependents(ctx context.Context, projectID, rootID string) (RootDependents, error) {
	if m == nil {
		return RootDependents{}, fmt.Errorf("session manager not configured")
	}
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	if projectID == "" || rootID == "" {
		return RootDependents{}, fmt.Errorf("project_id and root_id required")
	}
	if m.projects == nil {
		return RootDependents{}, fmt.Errorf("project registry not configured")
	}
	p, err := m.projects.Get(ctx, projectID)
	if err != nil {
		return RootDependents{}, err
	}
	roots := p.SourceRoots()
	detached, ok := projectroot.RootRefByID(roots, rootID)
	if !ok {
		return RootDependents{}, fmt.Errorf("%w: %s", project.ErrRootNotFound, rootID)
	}
	return m.dependentsOf(ctx, projectID, roots, &detached)
}

// ProjectDependents returns the work of a whole project, with or without
// folders. Commands count while they run in one of its folders.
func (m *Service) ProjectDependents(ctx context.Context, projectID string) (RootDependents, error) {
	if m == nil || m.projects == nil {
		return RootDependents{}, fmt.Errorf("project registry not configured")
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return RootDependents{}, fmt.Errorf("project_id required")
	}
	p, err := project.GetForRemoval(ctx, m.projects, projectID)
	if err != nil {
		return RootDependents{}, err
	}
	return m.dependentsOf(ctx, projectID, p.SourceRoots(), nil)
}

// dependentsOf lists the work that needs folder, or all work of the project
// when folder is nil.
func (m *Service) dependentsOf(ctx context.Context, projectID string, roots []projectroot.RootRef, folder *projectroot.RootRef) (RootDependents, error) {
	var out RootDependents
	if err := m.addWorkerDependents(ctx, &out, projectID, roots, folder); err != nil {
		return RootDependents{}, err
	}
	sessionIDs := map[string]struct{}(nil)
	if m.sessionStore != nil {
		sessions, err := m.sessionStore.List(ctx)
		if err != nil {
			return RootDependents{}, err
		}
		sessionIDs = make(map[string]struct{}, len(sessions))
		for _, sess := range sessions {
			if sess == nil || sess.ProjectID != projectID {
				continue
			}
			sessionIDs[sess.ID] = struct{}{}
			// With several folders a chat reaches all of them.
			elsewhere := folder != nil && len(roots) <= 1 && strings.TrimSpace(sess.WorkspaceRootID) != folder.ID
			if sess.Status == api.SessionStatusBusy && !elsewhere {
				out.Sessions = append(out.Sessions, RootDependentSession{SessionID: sess.ID, Status: sess.Status})
			}
		}
	}
	if folder != nil {
		m.addCommandDependents(ctx, &out, projectID, sessionIDs, roots, *folder)
		return out, nil
	}
	for _, root := range roots {
		m.addCommandDependents(ctx, &out, projectID, sessionIDs, roots, root)
	}
	return out, nil
}

func (m *Service) addWorkerDependents(ctx context.Context, out *RootDependents, projectID string, roots []projectroot.RootRef, folder *projectroot.RootRef) error {
	if m.workers == nil {
		return nil
	}
	tasks, err := m.workers.List(ctx, projectID)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		unsettled := task.Status.IsUnsettled()
		if !unsettled && !task.MergeStatus.IsInFlight() {
			continue
		}
		if folder != nil && !projectroot.WorkerTaskBindsRoot(task, *folder, roots) {
			continue
		}
		if unsettled {
			out.Workers = append(out.Workers, RootDependentWorker{
				JobID:     task.ID,
				SessionID: task.ParentSessionID,
				AgentType: task.AgentType,
				Status:    task.Status,
			})
			continue
		}
		change := RootDependentOverlay{OverlayID: strings.TrimSpace(task.OverlayID), JobID: task.ID, WorkerStatus: task.Status, SessionID: task.ParentSessionID}
		if change.OverlayID == "" {
			change.OverlayID = task.ID
		}
		if m.changes != nil {
			if change.MergedFiles, err = m.changes.LeftByInterruptedMerge(ctx, change.OverlayID); err != nil {
				return err
			}
		}
		out.Overlays = append(out.Overlays, change)
	}
	return nil
}

func (m *Service) addCommandDependents(ctx context.Context, out *RootDependents, projectID string, sessionIDs map[string]struct{}, roots []projectroot.RootRef, folder projectroot.RootRef) {
	if m.processes == nil {
		return
	}
	sessionCache := make(map[string]hydratedSessionMeta)
	for _, proc := range m.processes.ProjectProcessesUnderRoot(ctx, projectID, sessionIDs, folder.Path) {
		hydrated := m.hydrateProjectProcess(ctx, proc, roots, sessionCache)
		// Folders can lie inside one another.
		if slices.ContainsFunc(out.BackgroundProcesses, func(known RootDependentBackgroundProcess) bool {
			return known.Handle == proc.Handle && known.SessionID == hydrated.SessionID
		}) {
			continue
		}
		rootID := hydrated.RootID
		if rootID == "" {
			rootID = folder.ID
		}
		out.BackgroundProcesses = append(out.BackgroundProcesses, RootDependentBackgroundProcess{
			Handle:          proc.Handle,
			ProcessID:       proc.Handle,
			SessionID:       hydrated.SessionID,
			SessionTitle:    hydrated.SessionTitle,
			SessionArchived: hydrated.SessionArchived,
			Command:         hydrated.Command,
			RootID:          rootID,
			WorkingDir:      hydrated.WorkingDir,
			Cwd:             proc.Cwd,
			Ports:           hydrated.Ports,
		})
	}
}
