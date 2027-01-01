package editordoc

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestUnsavedPathMetadataIncludesDeletedDraftWithoutOpeningText(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"a.txt": "base", "clean.txt": "clean"})
	d := f.open(t, "a.txt")
	_ = f.open(t, "clean.txt")
	typed, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision}, Content: "human", EOL: "lf"})
	testutil.FailErr(t, "human draft", err)
	testutil.FailErr(t, "remove saved file", os.Remove(filepath.Join(f.root, "a.txt")))
	testutil.FailErr(t, "observe deletion", f.service.ObserveExternal(t.Context(), f.project, []PathRef{{RootID: f.rootID, Path: "a.txt"}}))
	stored, err := f.store.Get(t.Context(), typed.ID)
	testutil.FailErr(t, "accepted absent identity", err)
	f.service.replicas.mu.Lock()
	for id := range f.service.replicas.entries {
		f.service.replicas.evict(t.Context(), id)
	}
	f.service.replicas.mu.Unlock()
	var states []DocumentPathState
	testutil.FailErr(t, "unsaved metadata", f.service.VisitUnsavedDocuments(t.Context(), f.project.ID, f.project.SourceBranch, f.rootID, "", true, func(state DocumentPathState) error {
		states = append(states, state)
		return nil
	}))
	if len(states) != 1 || states[0].ID != typed.ID || !states[0].Absent || states[0].Revision != stored.Revision {
		t.Fatalf("unsaved metadata=%+v", states)
	}
	f.service.replicas.mu.Lock()
	defer f.service.replicas.mu.Unlock()
	if len(f.service.replicas.entries) != 0 {
		t.Fatal("metadata lookup opened a replica")
	}
}

func TestUnsavedExactPathUsesCompleteIdentityLookup(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"source": "base"})
	for _, path := range []string{"source", "missing", "nested/source"} {
		query, args := unsavedPathStatesQuery(f.project.ID, sourcebranch.Trunk, f.rootID, path, "", false)
		rows, err := f.store.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
		testutil.FailErr(t, "inspect exact path query", err)
		var details []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			testutil.FailErr(t, "read query plan", rows.Scan(&id, &parent, &unused, &detail))
			details = append(details, detail)
		}
		testutil.FailErr(t, "finish query plan", rows.Err())
		//nolint:sqlclosecheck // Closed at the end of each path iteration.
		testutil.FailErr(t, "close query plan", rows.Close())
		plan := strings.Join(details, "\n")
		if !strings.Contains(plan, "project_id=? AND branch_id=? AND root_id=? AND path=?") || strings.Contains(plan, "TEMP B-TREE") {
			t.Fatalf("exact lookup is not bounded by one identity: %s", plan)
		}
	}
}

func TestUnsavedPathPagesMatchScopeModel(t *testing.T) {
	f := newExternalFixture(t, map[string]string{"seed": "base"})
	seed := f.open(t, "seed")
	otherRoot := testdbseed.InsertProjectRoot(t, f.store.db, f.project.ID, t.TempDir())
	branches := []sourcebranch.ID{sourcebranch.Trunk, sourcebranch.ForWorktree(uuid.NewString())}
	var documents []Document
	for _, root := range []string{f.rootID, otherRoot} {
		for _, branch := range branches {
			for i := 0; i < documentStatusPageSize+3; i++ {
				d := *seed
				d.ID, d.RootID, d.BranchID = uuid.NewString(), root, branch
				d.Path = fmt.Sprintf("scope/%03d", i)
				d.Dirty, d.Diverged = i%3 != 0, i%3 == 0
				testutil.FailErr(t, "seed scoped metadata", f.store.Insert(t.Context(), &d))
				documents = append(documents, d)
			}
		}
	}
	for _, path := range []string{"scope", "scope0/sibling", "scope-extra", "scope/é", "scope/%_", "scope//nested", "elsewhere", "clean"} {
		d := *seed
		d.ID, d.Path, d.Dirty = uuid.NewString(), path, path != "clean"
		testutil.FailErr(t, "seed path boundary", f.store.Insert(t.Context(), &d))
		documents = append(documents, d)
	}
	// Every combination answers in SQL as the document itself does.
	for i := range 16 {
		d := *seed
		d.ID, d.Path = uuid.NewString(), fmt.Sprintf("scope/state-%02d", i)
		d.Dirty, d.Diverged, d.Absent = i&1 != 0, i&2 != 0, i&4 != 0
		if i&8 != 0 {
			d.HeldAgentVersionID = "held"
		}
		testutil.FailErr(t, "seed document state", f.store.Insert(t.Context(), &d))
		documents = append(documents, d)
	}
	dependents, err := f.service.LifecycleDependents(t.Context(), f.project.ID, "")
	testutil.FailErr(t, "list what a removal would lose", err)
	for _, d := range documents {
		listed := slices.ContainsFunc(dependents, func(dependent *Document) bool { return dependent.ID == d.ID })
		if listed != d.holdsUnsavedText() {
			t.Fatalf("removal lists %s: %v; dirty %v, absent %v, held %q", d.Path, listed, d.Dirty, d.Absent, d.HeldAgentVersionID)
		}
	}
	maxVisited := 0
	for _, root := range []string{"", f.rootID, otherRoot, "missing"} {
		for _, branch := range branches {
			for _, path := range []string{"", "scope", "scope/002", "scope/%_", "missing"} {
				for _, descendants := range []bool{false, true} {
					var want, got []string
					for _, d := range documents {
						if (!d.holdsUnsavedText() && !d.Diverged) || root != "" && (d.RootID != root || d.BranchID != branch) {
							continue
						}
						if path == "" || d.Path == path || descendants && strings.HasPrefix(d.Path, path+"/") {
							want = append(want, d.ID)
						}
					}
					slices.Sort(want)
					after := ""
					for {
						page, err := f.service.unsavedPathStatesPage(t.Context(), f.project.ID, branch, root, path, after, descendants)
						testutil.FailErr(t, "read scope page", err)
						if len(page) > documentStatusPageSize {
							t.Fatalf("unbounded page: %d", len(page))
						}
						for _, d := range page {
							got = append(got, d.ID)
						}
						if len(page) < documentStatusPageSize {
							break
						}
						after = page[len(page)-1].ID
					}
					if !slices.Equal(got, want) {
						t.Fatalf("root=%q branch=%q path=%q descendants=%v: got %d identities, want %d", root, branch, path, descendants, len(got), len(want))
					}
					if branch == sourcebranch.Trunk {
						var wantVisit, visited []string
						for _, d := range documents {
							if (!d.holdsUnsavedText() && !d.Diverged) || d.BranchID != branch || (root != "" && d.RootID != root) {
								continue
							}
							if path == "" || d.Path == path || descendants && strings.HasPrefix(d.Path, path+"/") {
								wantVisit = append(wantVisit, d.ID)
							}
						}
						slices.Sort(wantVisit)
						testutil.FailErr(t, "visit unsaved documents", f.service.VisitUnsavedDocuments(t.Context(), f.project.ID, branch, root, path, descendants, func(state DocumentPathState) error {
							visited = append(visited, state.ID)
							return nil
						}))
						if !slices.Equal(visited, wantVisit) {
							t.Fatalf("VisitUnsavedDocuments root=%q path=%q descendants=%v: got %d identities, want %d", root, path, descendants, len(visited), len(wantVisit))
						}
						if len(visited) > maxVisited {
							maxVisited = len(visited)
						}
					}
				}
			}
		}
	}
	if maxVisited <= documentStatusPageSize {
		t.Fatalf("VisitUnsavedDocuments maxVisited=%d, want > %d to exercise multi-page traversal", maxVisited, documentStatusPageSize)
	}
}
