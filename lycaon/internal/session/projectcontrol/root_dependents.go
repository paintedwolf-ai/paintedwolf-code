package projectcontrol

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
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
	// OwnSessionID is the worker's own session, which works for no one else.
	OwnSessionID string `json:"own_session_id,omitempty"`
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
	// Unreadable marks a job that cannot be read in full. Its changes can only be
	// given up with the folder, and Worker names it to the person who decides that.
	Unreadable bool   `json:"unreadable,omitempty"`
	Worker     string `json:"worker,omitempty"`
}

// identity is what a confirmation covers. A job that became unreadable, or
// readable again, is not the one that was shown.
func (o RootDependentOverlay) identity() string {
	id := o.OverlayID + "\x00" + o.JobID
	if o.Unreadable {
		id += "\x00unreadable"
	}
	return id
}

// RootDependentSession is a chat that prepares or runs a turn. The session of a
// listed worker is part of that worker.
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

// RootDependentBackgroundProcess is a live command that the removal would stop.
type RootDependentBackgroundProcess struct {
	ProjectBackgroundProcess api.ProjectBackgroundProcess `json:"process"`
	Cwd                      string                       `json:"cwd"`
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
	// Deletion stops every project command. A move only affects a command
	// running in a folder that moves.
	commandWait := project.PromotionWaitNone
	if slices.ContainsFunc(d.BackgroundProcesses, func(p RootDependentBackgroundProcess) bool { return p.ProjectBackgroundProcess.RootID != "" }) {
		commandWait = project.PromotionWaitCommand
	}
	unreadable := len(d.UnreadableWorkers())
	return []use{
		{count: len(d.Sessions), wait: project.PromotionWaitChat, holdsFolderList: true},
		{count: len(d.Workers), wait: project.PromotionWaitWorker, holdsFolderList: true},
		{count: len(d.Overlays) - unreadable, wait: project.PromotionWaitChanges, holdsFolderList: true},
		// Nobody can land or reject these, so waiting for them would never end.
		{count: unreadable},
		{count: len(d.BackgroundProcesses), wait: commandWait},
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
		Overlays:  uniqueSortedStrings(len(d.Overlays), func(i int) string { return d.Overlays[i].identity() }),
		Sessions:  uniqueSortedStrings(len(d.Sessions), func(i int) string { return d.Sessions[i].SessionID }),
		Documents: uniqueSortedStrings(len(d.Documents), func(i int) string { return d.Documents[i].DocumentID + "\x00" + d.Documents[i].Path }),
		BackgroundProcesses: uniqueSortedStrings(len(d.BackgroundProcesses), func(i int) string {
			p := d.BackgroundProcesses[i].ProjectBackgroundProcess
			return p.SessionID + "\x00" + p.ProcessID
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
	return append([]string{}, projectroot.UnionPaths(files)...)
}

// DocumentPaths names each document by its path, or by its ID when it has none.
func (d RootDependents) DocumentPaths() []string {
	return namesOf(len(d.Documents), func(i int) (string, string) { return d.Documents[i].Path, d.Documents[i].DocumentID })
}

// SessionTitles names each chat by its title, or by its ID when it has none.
func (d RootDependents) SessionTitles() []string {
	return namesOf(len(d.Sessions), func(i int) (string, string) { return d.Sessions[i].Title, d.Sessions[i].SessionID })
}

// UnreadableWorkers names the worker of each job whose changes cannot be read.
func (d RootDependents) UnreadableWorkers() []string {
	var out []string
	for _, o := range d.Overlays {
		if o.Unreadable {
			out = append(out, o.Worker)
		}
	}
	return out
}

func (d RootDependents) commandNames() []string {
	return namesOf(len(d.BackgroundProcesses), func(i int) (string, string) {
		p := d.BackgroundProcesses[i].ProjectBackgroundProcess
		return p.Command, p.ProcessID
	})
}

func namesOf(n int, item func(int) (name, id string)) []string {
	var out []string
	for i := range n {
		name, id := item(i)
		if shown := cmp.Or(strings.TrimSpace(name), strings.TrimSpace(id)); shown != "" {
			out = append(out, shown)
		}
	}
	return out
}

// Running names what still runs, for a person.
func (d RootDependents) Running() []string {
	var out []string
	for _, title := range d.SessionTitles() {
		out = append(out, "chat "+title)
	}
	for _, w := range d.Workers {
		out = append(out, "worker "+w.JobID)
	}
	for _, command := range d.commandNames() {
		out = append(out, "command "+command)
	}
	return out
}

// Adds reports whether live holds work or documents that are not in d. The
// change of a worker in d is not new, nor is its session.
func (d RootDependents) Adds(live RootDependents) bool {
	return adds(d.Workers, live.Workers, func(w RootDependentWorker) string { return w.JobID }) ||
		slices.ContainsFunc(live.Sessions, func(s RootDependentSession) bool {
			return !d.runsWorkerIn(s.SessionID) &&
				!slices.ContainsFunc(d.Sessions, func(known RootDependentSession) bool { return known.SessionID == s.SessionID })
		}) ||
		adds(d.BackgroundProcesses, live.BackgroundProcesses, func(p RootDependentBackgroundProcess) string {
			return p.ProjectBackgroundProcess.SessionID + "\x00" + p.ProjectBackgroundProcess.ProcessID
		}) ||
		adds(d.Documents, live.Documents, func(doc RootDependentDocument) string { return doc.DocumentID + "\x00" + doc.Path }) ||
		slices.ContainsFunc(live.Overlays, func(o RootDependentOverlay) bool {
			return !slices.ContainsFunc(d.Overlays, func(known RootDependentOverlay) bool { return known.identity() == o.identity() }) &&
				!slices.ContainsFunc(d.Workers, func(w RootDependentWorker) bool { return w.JobID == o.JobID })
		})
}

func (d RootDependents) runsWorkerIn(sessionID string) bool {
	return slices.ContainsFunc(d.Workers, func(w RootDependentWorker) bool { return w.OwnSessionID == sessionID })
}

func adds[T any](known, live []T, key func(T) string) bool {
	return slices.ContainsFunc(live, func(item T) bool {
		return !slices.ContainsFunc(known, func(other T) bool { return key(other) == key(item) })
	})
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
		entry := map[string]any{
			"overlay_id":    o.OverlayID,
			"job_id":        o.JobID,
			"worker_status": string(o.WorkerStatus),
			"session_id":    o.SessionID,
		}
		if o.Unreadable {
			entry["unreadable"], entry["worker"] = true, o.Worker
		}
		overlays = append(overlays, entry)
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
	for _, item := range d.BackgroundProcesses {
		p := item.ProjectBackgroundProcess
		entry := map[string]any{
			"handle":           p.ProcessID,
			"process_id":       p.ProcessID,
			"session_id":       p.SessionID,
			"session_title":    p.SessionTitle,
			"session_archived": p.SessionArchived,
			"command":          p.Command,
			"root_id":          p.RootID,
			"working_dir":      p.WorkingDir,
			"cwd":              item.Cwd,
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
	p, err := project.GetForRemoval(ctx, m.projects, projectID)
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
// folders, including commands that run outside its attached folders.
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
			// A chat reaches every folder of its project.
			if sess.Status.IsWorking() && !out.runsWorkerIn(sess.ID) {
				out.Sessions = append(out.Sessions, RootDependentSession{SessionID: sess.ID, Title: strings.TrimSpace(sess.Title), Status: sess.Status})
			}
		}
	}
	m.addCommandDependents(ctx, &out, projectID, sessionIDs, roots, folder)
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
		unsettled, unreadable := task.Status.IsUnsettled(), task.HasUnreadableChange()
		if !unsettled && !unreadable && !task.MergeStatus.IsInFlight() {
			continue
		}
		if folder != nil && !projectroot.WorkerTaskBindsRoot(task, *folder, roots) {
			continue
		}
		if unsettled {
			out.Workers = append(out.Workers, RootDependentWorker{
				JobID:        task.ID,
				SessionID:    task.ParentSessionID,
				AgentType:    task.AgentType,
				Status:       task.Status,
				OwnSessionID: task.ChildSessionID,
			})
			continue
		}
		change := RootDependentOverlay{
			OverlayID: cmp.Or(strings.TrimSpace(task.OverlayID), task.ID), JobID: task.ID,
			WorkerStatus: task.Status, SessionID: task.ParentSessionID, Unreadable: unreadable,
		}
		if unreadable {
			change.Worker = cmp.Or(task.WorkerName, m.names.Name(ctx, task.ID), task.ID)
		} else if m.changes != nil {
			if change.MergedFiles, err = m.changes.LeftByInterruptedMerge(ctx, change.OverlayID); err != nil {
				return err
			}
		}
		out.Overlays = append(out.Overlays, change)
	}
	return nil
}

func (m *Service) addCommandDependents(ctx context.Context, out *RootDependents, projectID string, sessionIDs map[string]struct{}, roots []projectroot.RootRef, folder *projectroot.RootRef) {
	if m.processes == nil {
		return
	}
	var within bgprocess.Folder
	if folder != nil {
		within = bgprocess.Folder{RootID: folder.ID, Dir: folder.Path}
	}
	sessionCache := make(map[string]hydratedSessionMeta)
	for _, proc := range m.processes.ProjectProcessesUnderRoot(ctx, projectID, sessionIDs, within) {
		hydrated := m.hydrateProjectProcess(ctx, proc, roots, sessionCache)
		if hydrated.RootID == "" && folder != nil {
			hydrated.RootID = folder.ID
		}
		out.BackgroundProcesses = append(out.BackgroundProcesses, RootDependentBackgroundProcess{
			ProjectBackgroundProcess: hydrated,
			Cwd:                      proc.Cwd,
		})
	}
}
