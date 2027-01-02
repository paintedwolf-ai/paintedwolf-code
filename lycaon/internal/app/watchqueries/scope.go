package watchqueries

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sqlshape"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// observedStore names an in-memory store, or the part of it that belongs to a
// project, one of its roots, or a session. An empty field covers every one.
type observedStore struct {
	store, project, root, session string
	// rearms limits a notice to the repeating watches that have fired and wait
	// for their condition to end.
	rearms bool
}

// reaches reports whether an advance of s can change what reader sees.
func (s observedStore) reaches(reader observedStore) bool {
	return s.store == reader.store &&
		(s.project == "" || s.project == reader.project) &&
		(s.root == "" || reader.root == "" || s.root == reader.root) &&
		(s.session == "" || s.session == reader.session)
}

// changedRoots says where an event took place. No roots stands for all roots
// of the project, and no project for a place the event does not tell.
type changedRoots struct {
	project string
	roots   []string
}

// placeOfEvent reads where a change took place.
func placeOfEvent(event wire.EventEnvelope) changedRoots {
	if place, ok := eventPlaces[event.Topic]; ok {
		return place(event.Data)
	}
	return changedRoots{}
}

// eventPlaces reads the place of each event that tells one.
var eventPlaces = map[wire.EventTopic]func(json.RawMessage) changedRoots{
	wire.EventTopicSourceChanged: placeIn(placeOfSourceChange),
	wire.EventTopicSourceIndex: placeIn(func(coverage wire.SourceIndexCoverageEvent) changedRoots {
		return placeOfRoot(coverage.ProjectID, coverage.RootID)
	}),
	wire.EventTopicSourceOperation: placeIn(func(operation wire.SourceOperationEvent) changedRoots {
		return changedRoots{project: operation.ProjectID}
	}),
	wire.EventTopicEditorDocument: placeIn(func(document wire.EditorDocumentEvent) changedRoots {
		return placeOfRoot(document.ProjectID, document.RootID)
	}),
}

func placeIn[T any](place func(T) changedRoots) func(json.RawMessage) changedRoots {
	return func(data json.RawMessage) changedRoots {
		var body T
		if json.Unmarshal(data, &body) != nil {
			return changedRoots{}
		}
		return place(body)
	}
}

func placeOfRoot(project, root string) changedRoots {
	place := changedRoots{project: project}
	place.add(root)
	return place
}

// placeOfSourceChange reads the changed roots. A Git change and a resync name no
// complete set of paths, so they concern the whole project.
func placeOfSourceChange(change wire.SourceChangesEvent) changedRoots {
	place := changedRoots{project: change.ProjectID}
	if change.Resync || change.GitChanged {
		return place
	}
	for _, entry := range change.Changes {
		if entry.RootID == "" {
			return changedRoots{project: change.ProjectID}
		}
		place.add(entry.RootID)
		place.add(entry.FromRootID)
	}
	return place
}

// changesOnlyFiles reports whether a source change left the repository's
// branches, tags and commits as they were.
func changesOnlyFiles(event wire.EventEnvelope) bool {
	var change wire.SourceChangesEvent
	return event.Topic == wire.EventTopicSourceChanged && json.Unmarshal(event.Data, &change) == nil && !change.GitChanged && !change.Resync
}

func (c *changedRoots) add(root string) {
	if root != "" && !slices.Contains(c.roots, root) {
		c.roots = append(c.roots, root)
	}
}

// scopesOfChange lists every project root that a change can show in: the
// changed ones, and those that share a directory or a repository with them.
// The host reports its own write to one project only, so the others depend on
// this. An unknown place reaches every reader.
func scopesOfChange(place changedRoots, projects []project.Project) []observedStore {
	everything := []observedStore{{}}
	if place.project == "" {
		return everything
	}
	i := slices.IndexFunc(projects, func(p project.Project) bool { return p.ID == place.project })
	if i < 0 {
		return everything
	}
	var changed []string
	found := 0
	for _, root := range projects[i].Roots {
		if len(place.roots) == 0 || slices.Contains(place.roots, root.ID) {
			locations, known := rootLocations(root.Path)
			if !known {
				return everything
			}
			changed = append(changed, locations...)
			found++
		}
	}
	if found < len(place.roots) {
		return everything
	}
	var scopes []observedStore
	if len(place.roots) == 0 {
		scopes = append(scopes, observedStore{project: place.project})
	}
	for _, p := range projects {
		if len(place.roots) == 0 && p.ID == place.project {
			continue
		}
		for _, root := range p.Roots {
			if locations, known := rootLocations(root.Path); !known || locationsMeet(changed, locations) {
				scopes = append(scopes, observedStore{project: p.ID, root: root.ID})
			}
		}
	}
	return scopes
}

// rootLocations lists the directories whose content a root's relations read:
// the root itself and the repository it lies in. known is false when that
// repository could not be read.
func rootLocations(path string) (locations []string, known bool) {
	locations = []string{gitrepo.CanonicalDir(path)}
	repo, err := gitrepo.Discover(path)
	if err != nil {
		return locations, errors.Is(err, gitrepo.ErrNotRepository)
	}
	locations = append(locations, repo.Root, repo.GitDir, repo.CommonDir)
	return slices.DeleteFunc(locations, func(location string) bool { return location == "" }), true
}

func locationsMeet(a, b []string) bool {
	return slices.ContainsFunc(a, func(x string) bool {
		return slices.ContainsFunc(b, func(y string) bool { return holdsPath(x, y) || holdsPath(y, x) })
	})
}

func holdsPath(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// scopes resolves an event's place. Failing to read the projects leaves the
// place unknown.
func (p *Queries) scopes(ctx context.Context, event wire.EventEnvelope) []observedStore {
	place := placeOfEvent(event)
	if place.project == "" || p.projects == nil {
		return []observedStore{{}}
	}
	projects, err := p.projects(ctx)
	if err != nil {
		return []observedStore{{}}
	}
	return scopesOfChange(place, projects)
}

// byProject turns each row that names a folder into one for every project that
// can see a change there. A folder whose projects are not known reaches all.
func (p *Queries) byProject(ctx context.Context, rows []db.WakeWorkRow) []db.WakeWorkRow {
	if p.projects == nil || !slices.ContainsFunc(rows, func(row db.WakeWorkRow) bool { return row.Folder != "" }) {
		return rows
	}
	projects, err := p.projects(ctx)
	if err != nil {
		return rows
	}
	seeing := map[string][]string{}
	var out []db.WakeWorkRow
	for _, row := range rows {
		if row.Folder == "" {
			out = append(out, row)
			continue
		}
		ids, known := seeing[row.Folder]
		if !known {
			ids = projectsSeeingScansOf(row.Folder, projects)
			seeing[row.Folder] = ids
		}
		if len(ids) == 0 {
			out = append(out, row)
		}
		for _, id := range ids {
			row.ProjectID = id
			out = append(out, row)
		}
	}
	return out
}

// projectsSeeingScansOf lists the projects that hold folder, and those that
// share a folder with one of them: a full pass covers every folder of its
// project, so its state in one depends on the scans of the others.
func projectsSeeingScansOf(folder string, projects []project.Project) []string {
	folder = gitrepo.CanonicalDir(folder)
	folders := make([][]string, len(projects))
	pass := map[string]bool{}
	for i, p := range projects {
		for _, root := range p.Roots {
			if f := gitrepo.CanonicalDir(root.Path); f != "" {
				folders[i] = append(folders[i], f)
			}
		}
		if slices.Contains(folders[i], folder) {
			for _, f := range folders[i] {
				pass[f] = true
			}
		}
	}
	var ids []string
	for i, p := range projects {
		if slices.ContainsFunc(folders[i], func(f string) bool { return pass[f] }) {
			ids = append(ids, p.ID)
		}
	}
	return ids
}

// draftState is what git_status shows of one editor document.
type draftState struct {
	root, path string
	unsaved    bool
}

// changesDraft reports whether an editor event can change which paths have an
// unsaved draft. Typing in a draft changes nothing a relation shows.
func (p *Queries) changesDraft(event wire.EventEnvelope) bool {
	var document wire.EditorDocumentEvent
	if json.Unmarshal(event.Data, &document) != nil || document.ID == "" {
		return true
	}
	state := draftState{root: document.RootID, path: document.Path, unsaved: document.Dirty}
	previous, known := p.drafts[document.ID]
	p.drafts[document.ID] = state
	return !known || previous != state
}

// needsWatchedFiles reports whether an input advances only while the project's
// files are watched. The ledger records outside changes that the watcher sees.
func needsWatchedFiles(input sqlshape.RevisionInput) bool {
	return input.Store == sourceCatalogStore || input.Store == repositoryStore || input.Store == repositoryRefsStore || input.Table == "source_effects"
}

// followProjects keeps the files of every project watched whose files or
// repository a live subscription reads. An idle project is otherwise parked,
// and its changes would reach nobody.
func (p *Queries) followProjects(ctx context.Context) {
	if p.follow == nil {
		return
	}
	wanted := p.engine.ProjectsReading(needsWatchedFiles)
	for _, id := range wanted {
		if p.followed[id] == nil {
			p.followed[id] = p.follow(ctx, id)
		}
	}
	for id, release := range p.followed {
		if !slices.Contains(wanted, id) {
			release()
			delete(p.followed, id)
		}
	}
}

func (p *Queries) releaseProjects() {
	for id, release := range p.followed {
		release()
		delete(p.followed, id)
	}
}
