package projectcontrol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// RootDependentWorker is an in-flight worker job bound to a folder root.
type RootDependentWorker struct {
	JobID     string           `json:"job_id"`
	SessionID string           `json:"session_id"`
	AgentType string           `json:"agent_type,omitempty"`
	Status    api.WorkerStatus `json:"status"`
}

// RootDependentOverlay is a completed write overlay awaiting promote/reject on a root.
type RootDependentOverlay struct {
	OverlayID string `json:"overlay_id"`
	JobID     string `json:"job_id"`
	SessionID string `json:"session_id"`
}

// RootDependentSession is a busy or preparing coordinator session bound to a project or root.
type RootDependentSession struct {
	SessionID string            `json:"session_id"`
	Title     string            `json:"title,omitempty"`
	Status    api.SessionStatus `json:"status"`
}

// RootDependentDocument is an open or unsaved editor document under a project root.
type RootDependentDocument struct {
	DocumentID string `json:"document_id"`
	Path       string `json:"path"`
}

// RootDependentBackgroundProcess is a live background command whose working directory is within a folder root.
type RootDependentBackgroundProcess struct {
	Handle          string          `json:"handle"`
	ProcessID       string          `json:"process_id"`
	ProjectID       string          `json:"-"`
	SessionID       string          `json:"session_id"`
	SessionTitle    string          `json:"session_title,omitempty"`
	SessionArchived bool            `json:"session_archived,omitempty"`
	Command         string          `json:"command,omitempty"`
	RootID          string          `json:"root_id,omitempty"`
	WorkingDir      string          `json:"working_dir,omitempty"`
	Cwd             string          `json:"cwd"`
	Ports           []string        `json:"ports,omitempty"`
	StartedAt       time.Time       `json:"-"`
	Liveness        api.JobLiveness `json:"-"`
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
			"overlay_id": o.OverlayID,
			"job_id":     o.JobID,
			"session_id": o.SessionID,
		})
	}
	sessions := make([]map[string]any, 0, len(d.Sessions))
	for _, s := range d.Sessions {
		entry := map[string]any{
			"session_id": s.SessionID,
			"status":     string(s.Status),
		}
		if title := strings.TrimSpace(s.Title); title != "" {
			entry["title"] = title
		}
		sessions = append(sessions, entry)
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
	}
}

// ProjectBackgroundProcesses returns wire background process records built directly
// from the background commands already collected in d.
func (d RootDependents) ProjectBackgroundProcesses(projectID string) []api.ProjectBackgroundProcess {
	if len(d.BackgroundProcesses) == 0 {
		return nil
	}
	out := make([]api.ProjectBackgroundProcess, 0, len(d.BackgroundProcesses))
	for _, p := range d.BackgroundProcesses {
		processID := p.ProcessID
		if processID == "" {
			processID = p.Handle
		}
		pid := p.ProjectID
		if pid == "" {
			pid = projectID
		}
		out = append(out, api.ProjectBackgroundProcess{
			ProcessID:       processID,
			ProjectID:       pid,
			SessionID:       p.SessionID,
			SessionTitle:    p.SessionTitle,
			SessionArchived: p.SessionArchived,
			Command:         p.Command,
			RootID:          p.RootID,
			WorkingDir:      p.WorkingDir,
			Ports:           append([]string(nil), p.Ports...),
			StartedAt:       p.StartedAt,
			Running:         true,
			Liveness:        p.Liveness,
		})
	}
	return out
}

// DocumentPaths returns the display path (falling back to document_id) for each dependent document.
func (d RootDependents) DocumentPaths() []string {
	if len(d.Documents) == 0 {
		return nil
	}
	out := make([]string, 0, len(d.Documents))
	for _, doc := range d.Documents {
		name := strings.TrimSpace(doc.Path)
		if name == "" {
			name = strings.TrimSpace(doc.DocumentID)
		}
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

// SessionTitles returns the display title (falling back to session_id) for each dependent session.
func (d RootDependents) SessionTitles() []string {
	if len(d.Sessions) == 0 {
		return nil
	}
	out := make([]string, 0, len(d.Sessions))
	for _, sess := range d.Sessions {
		name := strings.TrimSpace(sess.Title)
		if name == "" {
			name = strings.TrimSpace(sess.SessionID)
		}
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

func (d RootDependents) merge(other RootDependents) RootDependents {
	seenWorker := map[string]struct{}{}
	seenOverlay := map[string]struct{}{}
	seenSession := map[string]struct{}{}
	seenDocument := map[string]struct{}{}
	seenProcess := map[string]struct{}{}
	out := RootDependents{}
	appendUnique := func() {
		for _, w := range d.Workers {
			if _, ok := seenWorker[w.JobID]; ok {
				continue
			}
			seenWorker[w.JobID] = struct{}{}
			out.Workers = append(out.Workers, w)
		}
		for _, w := range other.Workers {
			if _, ok := seenWorker[w.JobID]; ok {
				continue
			}
			seenWorker[w.JobID] = struct{}{}
			out.Workers = append(out.Workers, w)
		}
		for _, o := range d.Overlays {
			if _, ok := seenOverlay[o.JobID]; ok {
				continue
			}
			seenOverlay[o.JobID] = struct{}{}
			out.Overlays = append(out.Overlays, o)
		}
		for _, o := range other.Overlays {
			if _, ok := seenOverlay[o.JobID]; ok {
				continue
			}
			seenOverlay[o.JobID] = struct{}{}
			out.Overlays = append(out.Overlays, o)
		}
		for _, s := range d.Sessions {
			if _, ok := seenSession[s.SessionID]; ok {
				continue
			}
			seenSession[s.SessionID] = struct{}{}
			out.Sessions = append(out.Sessions, s)
		}
		for _, s := range other.Sessions {
			if _, ok := seenSession[s.SessionID]; ok {
				continue
			}
			seenSession[s.SessionID] = struct{}{}
			out.Sessions = append(out.Sessions, s)
		}
		for _, document := range append(d.Documents, other.Documents...) {
			if _, ok := seenDocument[document.DocumentID]; ok {
				continue
			}
			seenDocument[document.DocumentID] = struct{}{}
			out.Documents = append(out.Documents, document)
		}
		for _, proc := range append(d.BackgroundProcesses, other.BackgroundProcesses...) {
			key := proc.SessionID + "/" + proc.Handle
			if _, ok := seenProcess[key]; ok {
				continue
			}
			seenProcess[key] = struct{}{}
			out.BackgroundProcesses = append(out.BackgroundProcesses, proc)
		}
	}
	appendUnique()
	return out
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
	return m.rootDependentsFor(ctx, projectID, detached, roots)
}

// ProjectDependents reads every kind of dependent once by project (delete / full stop).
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
	roots := p.SourceRoots()
	var out RootDependents
	if lister := m.workers; lister != nil {
		inFlight, err := lister.List(ctx, projectID, api.WorkerStatusUnsettledValues()...)
		if err != nil {
			return RootDependents{}, err
		}
		for _, task := range inFlight {
			out.Workers = append(out.Workers, RootDependentWorker{
				JobID:     task.ID,
				SessionID: task.ParentSessionID,
				AgentType: task.AgentType,
				Status:    task.Status,
			})
		}
		complete, err := lister.List(ctx, projectID, api.WorkerStatusComplete)
		if err != nil {
			return RootDependents{}, err
		}
		for _, task := range complete {
			if !task.EffectiveScope().IsWrite() || strings.TrimSpace(task.WorkspaceRoot) == "" {
				continue
			}
			if task.MergeStatus != api.WorkerMergeStatusPending {
				continue
			}
			overlayID := strings.TrimSpace(task.OverlayID)
			if overlayID == "" {
				overlayID = task.ID
			}
			out.Overlays = append(out.Overlays, RootDependentOverlay{
				OverlayID: overlayID,
				JobID:     task.ID,
				SessionID: task.ParentSessionID,
			})
		}
	}
	projectSessionIDs := map[string]struct{}(nil)
	if m.sessionStore != nil {
		sessions, err := m.sessionStore.List(ctx)
		if err != nil {
			return RootDependents{}, err
		}
		projectSessionIDs = make(map[string]struct{}, len(sessions))
		for _, sess := range sessions {
			if sess == nil || sess.ProjectID != projectID {
				continue
			}
			projectSessionIDs[sess.ID] = struct{}{}
			if sess.Status != api.SessionStatusBusy && sess.Status != api.SessionStatusPreparing {
				continue
			}
			out.Sessions = append(out.Sessions, RootDependentSession{
				SessionID: sess.ID,
				Title:     strings.TrimSpace(sess.Title),
				Status:    sess.Status,
			})
		}
	}
	if m.processes != nil {
		rows := m.processes.ProjectProcessesUnderRoot(ctx, projectID, projectSessionIDs, "")
		sessionCache := make(map[string]hydratedSessionMeta, len(rows))
		for _, row := range rows {
			if !row.Running {
				continue
			}
			hydrated := m.hydrateProjectProcess(ctx, row, roots, sessionCache)
			out.BackgroundProcesses = append(out.BackgroundProcesses, RootDependentBackgroundProcess{
				Handle:          row.Handle,
				ProcessID:       row.Handle,
				ProjectID:       hydrated.ProjectID,
				SessionID:       hydrated.SessionID,
				SessionTitle:    hydrated.SessionTitle,
				SessionArchived: hydrated.SessionArchived,
				Command:         hydrated.Command,
				RootID:          hydrated.RootID,
				WorkingDir:      hydrated.WorkingDir,
				Cwd:             row.Cwd,
				Ports:           hydrated.Ports,
				StartedAt:       hydrated.StartedAt,
				Liveness:        hydrated.Liveness,
			})
		}
	}
	return out, nil
}

func (m *Service) rootDependentsFor(ctx context.Context, projectID string, detached projectroot.RootRef, projectRoots []projectroot.RootRef) (RootDependents, error) {
	var out RootDependents
	if lister := m.workers; lister != nil {
		inFlight, err := lister.List(ctx, projectID, api.WorkerStatusUnsettledValues()...)
		if err != nil {
			return RootDependents{}, err
		}
		for _, task := range inFlight {
			if !projectroot.WorkerTaskBindsRoot(task, detached, projectRoots) {
				continue
			}
			out.Workers = append(out.Workers, RootDependentWorker{
				JobID:     task.ID,
				SessionID: task.ParentSessionID,
				AgentType: task.AgentType,
				Status:    task.Status,
			})
		}
		complete, err := lister.List(ctx, projectID, api.WorkerStatusComplete)
		if err != nil {
			return RootDependents{}, err
		}
		for _, task := range complete {
			if !task.EffectiveScope().IsWrite() || strings.TrimSpace(task.WorkspaceRoot) == "" {
				continue
			}
			if task.MergeStatus != api.WorkerMergeStatusPending {
				continue
			}
			if !projectroot.WorkerTaskBindsRoot(task, detached, projectRoots) {
				continue
			}
			overlayID := strings.TrimSpace(task.OverlayID)
			if overlayID == "" {
				overlayID = task.ID
			}
			out.Overlays = append(out.Overlays, RootDependentOverlay{
				OverlayID: overlayID,
				JobID:     task.ID,
				SessionID: task.ParentSessionID,
			})
		}
	}
	projectSessionIDs := map[string]struct{}(nil)
	if m.sessionStore != nil {
		sessions, err := m.sessionStore.List(ctx)
		if err != nil {
			return RootDependents{}, err
		}
		projectSessionIDs = make(map[string]struct{}, len(sessions))
		for _, sess := range sessions {
			if sess == nil || sess.ProjectID != projectID {
				continue
			}
			projectSessionIDs[sess.ID] = struct{}{}
			if len(projectRoots) <= 1 && strings.TrimSpace(sess.WorkspaceRootID) != detached.ID {
				continue
			}
			if sess.Status != api.SessionStatusBusy && sess.Status != api.SessionStatusPreparing {
				continue
			}
			out.Sessions = append(out.Sessions, RootDependentSession{
				SessionID: sess.ID,
				Title:     strings.TrimSpace(sess.Title),
				Status:    sess.Status,
			})
		}
	}
	if m.processes != nil {
		sessionCache := make(map[string]hydratedSessionMeta)
		for _, proc := range m.processes.ProjectProcessesUnderRoot(ctx, projectID, projectSessionIDs, detached.Path) {
			hydrated := m.hydrateProjectProcess(ctx, proc, projectRoots, sessionCache)
			rootID := hydrated.RootID
			if rootID == "" {
				rootID = detached.ID
			}
			out.BackgroundProcesses = append(out.BackgroundProcesses, RootDependentBackgroundProcess{
				Handle:          proc.Handle,
				ProcessID:       proc.Handle,
				ProjectID:       hydrated.ProjectID,
				SessionID:       hydrated.SessionID,
				SessionTitle:    hydrated.SessionTitle,
				SessionArchived: hydrated.SessionArchived,
				Command:         hydrated.Command,
				RootID:          rootID,
				WorkingDir:      hydrated.WorkingDir,
				Cwd:             proc.Cwd,
				Ports:           hydrated.Ports,
				StartedAt:       hydrated.StartedAt,
				Liveness:        hydrated.Liveness,
			})
		}
	}
	return out, nil
}
