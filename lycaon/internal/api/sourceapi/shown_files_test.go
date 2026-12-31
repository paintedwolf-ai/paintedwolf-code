package sourceapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/viewstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubShownProjects struct {
	project.Registry
	projects map[string]*project.Project
	errs     map[string]error
}

func (s *stubShownProjects) Get(_ context.Context, id string) (*project.Project, error) {
	if err, ok := s.errs[id]; ok {
		return nil, err
	}
	p, ok := s.projects[id]
	if !ok {
		return nil, project.ErrNotFound
	}
	return p, nil
}

type stubShownDocs struct {
	docs map[string]*editordoc.Document
	errs map[string]error
}

func (s *stubShownDocs) CurrentSnapshot(_ context.Context, _, docID string) (*editordoc.Document, error) {
	if err, ok := s.errs[docID]; ok {
		return nil, err
	}
	d, ok := s.docs[docID]
	if !ok {
		return nil, editordoc.ErrNotFound
	}
	return d, nil
}

func TestShownFilesOnScreenKeepsUnreadAndDropsGoneOrUnshown(t *testing.T) {
	rootDir := t.TempDir()
	const (
		projID  = "proj-1"
		rootID  = "root-1"
		docOne  = "doc-1"
		docTwo  = "doc-2"
		diffRel = "diff.txt"
	)
	p := &project.Project{
		ID:    projID,
		Roots: []project.Root{{ID: rootID, Path: rootDir, IsPrimary: true}},
	}
	projects := &stubShownProjects{
		projects: map[string]*project.Project{projID: p},
		errs:     map[string]error{},
	}
	docs := &stubShownDocs{
		docs: map[string]*editordoc.Document{
			docOne: {ID: docOne, ProjectID: projID, RootID: rootID, Path: "one.txt"},
			docTwo: {ID: docTwo, ProjectID: projID, RootID: rootID, Path: "two.txt"},
		},
		errs: map[string]error{},
	}
	views := viewstate.New(nil)
	testutil.FailErr(t, "show doc-1", views.Replace(projID, "person-1", wire.ReplaceProjectViewRequest{
		ClientID: "win-1", Editor: &wire.ViewReportEditor{DocumentID: docOne},
	}))
	testutil.FailErr(t, "show doc-2 and diff", views.Replace(projID, "person-2", wire.ReplaceProjectViewRequest{
		ClientID: "win-2",
		Editor:   &wire.ViewReportEditor{DocumentID: docTwo},
		Diff:     &wire.ViewReportPath{RootID: rootID, Path: diffRel},
	}))

	sf := &shownFiles{documents: docs, projects: projects, views: views}
	pathOne := filepath.Join(rootDir, "one.txt")
	pathTwo := filepath.Join(rootDir, "two.txt")
	pathDiff := filepath.Join(rootDir, diffRel)

	// Initial readable pass tracks both documents and the diff.
	got := sf.onScreen(t.Context())
	if len(got) != 3 {
		t.Fatalf("initial onScreen = %+v, want all three", got)
	}
	if _, ok := got[pathOne][shownFile{root: rootDir, rel: "one.txt"}]; !ok {
		t.Fatalf("initial onScreen missing %s: %+v", pathOne, got)
	}
	if _, ok := got[pathTwo][shownFile{root: rootDir, rel: "two.txt"}]; !ok {
		t.Fatalf("initial onScreen missing %s: %+v", pathTwo, got)
	}
	if _, ok := got[pathDiff][shownFile{root: rootDir, rel: diffRel}]; !ok {
		t.Fatalf("initial onScreen missing %s: %+v", pathDiff, got)
	}

	// Transient document read error on doc-1 keeps doc-1 alongside doc-2 and diff.
	docs.errs[docOne] = errors.New("temporary doc read failure")
	got = sf.onScreen(t.Context())
	if _, ok := got[pathOne][shownFile{root: rootDir, rel: "one.txt"}]; !ok {
		t.Fatalf("transient doc read error dropped %s: %+v", pathOne, got)
	}
	if _, ok := got[pathTwo][shownFile{root: rootDir, rel: "two.txt"}]; !ok {
		t.Fatalf("transient doc read error dropped %s: %+v", pathTwo, got)
	}
	delete(docs.errs, docOne)

	// Transient project read error keeps still-shown docs and diff, while dropping
	// a document that is no longer shown.
	testutil.FailErr(t, "clear win-1", views.Replace(projID, "person-1", wire.ReplaceProjectViewRequest{ClientID: "win-1"}))
	projects.errs[projID] = errors.New("temporary project read failure")
	got = sf.onScreen(t.Context())
	if _, ok := got[pathOne]; ok {
		t.Fatalf("unshown doc-1 was kept during project read error: %+v", got)
	}
	if _, ok := got[pathTwo][shownFile{root: rootDir, rel: "two.txt"}]; !ok {
		t.Fatalf("transient project read error dropped still-shown %s: %+v", pathTwo, got)
	}
	if _, ok := got[pathDiff][shownFile{root: rootDir, rel: diffRel}]; !ok {
		t.Fatalf("transient project read error dropped still-shown %s: %+v", pathDiff, got)
	}
	delete(projects.errs, projID)

	// Explicit editordoc.ErrNotFound drops doc-2 while keeping the diff.
	docs.errs[docTwo] = editordoc.ErrNotFound
	got = sf.onScreen(t.Context())
	if _, ok := got[pathTwo]; ok {
		t.Fatalf("editordoc.ErrNotFound did not drop %s: %+v", pathTwo, got)
	}
	if _, ok := got[pathDiff][shownFile{root: rootDir, rel: diffRel}]; !ok {
		t.Fatalf("editordoc.ErrNotFound dropped unrelated diff %s: %+v", pathDiff, got)
	}

	// Foreign-branch documents and worker-scoped diffs at the same root/path are
	// excluded while matching-branch documents and ordinary diffs are followed.
	const (
		docForeign     = "doc-foreign"
		foreignRel     = "foreign.txt"
		workerDiffRel  = "worker-diff.txt"
		matchDoc       = "doc-match"
		matchRel       = "match.txt"
	)
	docs.docs[docForeign] = &editordoc.Document{ID: docForeign, ProjectID: projID, RootID: rootID, BranchID: "other-branch", Path: foreignRel}
	docs.docs[matchDoc] = &editordoc.Document{ID: matchDoc, ProjectID: projID, RootID: rootID, BranchID: p.BranchForRoot(rootID), Path: matchRel}
	testutil.FailErr(t, "show foreign doc and worker diff", views.Replace(projID, "person-3", wire.ReplaceProjectViewRequest{
		ClientID: "win-3",
		Editor:   &wire.ViewReportEditor{DocumentID: docForeign},
		Diff:     &wire.ViewReportPath{RootID: rootID, Path: workerDiffRel, WorkspaceKey: "worker-1"},
	}))
	testutil.FailErr(t, "show matching doc", views.Replace(projID, "person-4", wire.ReplaceProjectViewRequest{
		ClientID: "win-4",
		Editor:   &wire.ViewReportEditor{DocumentID: matchDoc},
	}))
	got = sf.onScreen(t.Context())
	if _, ok := got[filepath.Join(rootDir, foreignRel)]; ok {
		t.Fatalf("foreign-branch doc unexpectedly followed: %+v", got)
	}
	if _, ok := got[filepath.Join(rootDir, workerDiffRel)]; ok {
		t.Fatalf("worker-scoped diff unexpectedly followed: %+v", got)
	}
	if _, ok := got[filepath.Join(rootDir, matchRel)][shownFile{root: rootDir, rel: matchRel}]; !ok {
		t.Fatalf("matching-branch doc control missing: %+v", got)
	}
	if _, ok := got[pathDiff][shownFile{root: rootDir, rel: diffRel}]; !ok {
		t.Fatalf("ordinary diff control missing: %+v", got)
	}
		t.Fatalf("diff should remain while project is present: %+v", got)
	}
	delete(docs.errs, docTwo)

	// Explicit project.ErrNotFound drops remaining entries for the project.
	projects.errs[projID] = project.ErrNotFound
	got = sf.onScreen(t.Context())
	if len(got) != 0 {
		t.Fatalf("project.ErrNotFound left %+v, want empty", got)
	}
}

func TestShownFilesOnScreenKeepsAllOverlappingProjectAddresses(t *testing.T) {
	parentRoot := t.TempDir()
	childRoot := filepath.Join(parentRoot, "sub")
	sharedPath := filepath.Join(childRoot, "shared.txt")

	projects := &stubShownProjects{
		projects: map[string]*project.Project{
			"p-parent": {ID: "p-parent", Roots: []project.Root{{ID: "r-parent", Path: parentRoot, IsPrimary: true}}},
			"p-child":  {ID: "p-child", Roots: []project.Root{{ID: "r-child", Path: childRoot, IsPrimary: true}}},
		},
		errs: map[string]error{},
	}
	docs := &stubShownDocs{
		docs: map[string]*editordoc.Document{
			"doc-parent": {ID: "doc-parent", ProjectID: "p-parent", RootID: "r-parent", Path: "sub/shared.txt"},
			"doc-child":  {ID: "doc-child", ProjectID: "p-child", RootID: "r-child", Path: "shared.txt"},
		},
		errs: map[string]error{},
	}
	views := viewstate.New(nil)
	testutil.FailErr(t, "show parent", views.Replace("p-parent", "u1", wire.ReplaceProjectViewRequest{
		ClientID: "w1", Editor: &wire.ViewReportEditor{DocumentID: "doc-parent"},
	}))
	testutil.FailErr(t, "show child", views.Replace("p-child", "u2", wire.ReplaceProjectViewRequest{
		ClientID: "w2", Editor: &wire.ViewReportEditor{DocumentID: "doc-child"},
	}))

	sf := &shownFiles{documents: docs, projects: projects, views: views}
	got := sf.onScreen(t.Context())
	targets := got[sharedPath]
	if len(targets) != 2 {
		t.Fatalf("overlapping targets for %s = %+v, want 2", sharedPath, targets)
	}
	if _, ok := targets[shownFile{root: parentRoot, rel: "sub/shared.txt"}]; !ok {
		t.Fatalf("missing parent address in %+v", targets)
	}
	if _, ok := targets[shownFile{root: childRoot, rel: "shared.txt"}]; !ok {
		t.Fatalf("missing child address in %+v", targets)
	}

	// Transient read failure on parent keeps both addresses under the one path.
	projects.errs["p-parent"] = errors.New("temporary parent read error")
	got = sf.onScreen(t.Context())
	if len(got[sharedPath]) != 2 {
		t.Fatalf("transient parent error lost overlapping address: %+v", got[sharedPath])
	}
}

func TestShownFilesSettleDropsExpiredWindowAndKeepsLiveSibling(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "one.txt")
	testutil.FailErr(t, "write one.txt", os.WriteFile(filePath, []byte("initial"), 0o600))

	const (
		projID = "proj-exp"
		rootID = "root-exp"
		docID  = "doc-exp"
	)
	projects := &stubShownProjects{
		projects: map[string]*project.Project{
			projID: {ID: projID, Roots: []project.Root{{ID: rootID, Path: rootDir, IsPrimary: true}}},
		},
		errs: map[string]error{},
	}
	docs := &stubShownDocs{
		docs: map[string]*editordoc.Document{
			docID: {ID: docID, ProjectID: projID, RootID: rootID, Path: "one.txt"},
		},
		errs: map[string]error{},
	}

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 27, 3, 0, 0, 0, time.UTC)
	views := viewstate.New(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var notified int
	sf := &shownFiles{
		documents: docs,
		projects:  projects,
		views:     views,
		changed:   make(map[string]struct{}),
		notify: func(_ context.Context, root, rel string) {
			if filepath.Clean(root) == filepath.Clean(rootDir) && rel == "one.txt" {
				notified++
			}
		},
	}
	sf.set = pathnotice.New(func(string) {})
	t.Cleanup(sf.set.Close)

	// Part 1: sole window reports one.txt, then expires without a final report.
	testutil.FailErr(t, "show win-1", views.Replace(projID, "u1", wire.ReplaceProjectViewRequest{
		ClientID: "win-1", Editor: &wire.ViewReportEditor{DocumentID: docID},
	}))
	sf.following.Lock()
	sf.syncFollowing(t.Context())
	sf.following.Unlock()
	if notified != 1 {
		t.Fatalf("initial notification count = %d, want 1", notified)
	}
	notified = 0

	advance(viewstate.TTL + time.Second)
	testutil.FailErr(t, "modify one.txt after expiry", os.WriteFile(filePath, []byte("after-expiry"), 0o600))
	sf.mu.Lock()
	sf.changed[filePath] = struct{}{}
	sf.settling = true
	sf.mu.Unlock()
	sf.settle(t.Context())

	if len(sf.files) != 0 {
		t.Fatalf("expired window left files followed: %+v", sf.files)
	}
	res := sf.set.Follow([]string{filePath})
	if len(res.Missed) != 0 {
		t.Fatalf("probe watch after expiry missed: %v", res.Missed)
	}
	if len(res.Added) != 1 || res.Added[0] != filePath {
		t.Fatal("kernel watch on expired window's file was not dropped")
	}
	sf.set.Follow(nil)
	if notified != 0 {
		t.Fatalf("expired window announced %d changes, want 0", notified)
	}

	// Part 2: two windows show one.txt; win-1 expires while win-2 stays live.
	testutil.FailErr(t, "show win-1 again", views.Replace(projID, "u1", wire.ReplaceProjectViewRequest{
		ClientID: "win-1", Editor: &wire.ViewReportEditor{DocumentID: docID},
	}))
	testutil.FailErr(t, "show win-2", views.Replace(projID, "u2", wire.ReplaceProjectViewRequest{
		ClientID: "win-2", Editor: &wire.ViewReportEditor{DocumentID: docID},
	}))
	sf.following.Lock()
	sf.syncFollowing(t.Context())
	sf.following.Unlock()

	advance(viewstate.TTL / 2)
	testutil.FailErr(t, "renew win-2", views.Replace(projID, "u2", wire.ReplaceProjectViewRequest{
		ClientID: "win-2", Editor: &wire.ViewReportEditor{DocumentID: docID},
	}))
	advance(viewstate.TTL/2 + time.Second)
	notified = 0

	testutil.FailErr(t, "modify one.txt with live win-2", os.WriteFile(filePath, []byte("with-live-sibling"), 0o600))
	sf.mu.Lock()
	sf.changed[filePath] = struct{}{}
	sf.settling = true
	sf.mu.Unlock()
	sf.settle(t.Context())

	if _, ok := sf.files[filePath]; !ok {
		t.Fatalf("live sibling lost file watch: %+v", sf.files)
	}
	res = sf.set.Follow([]string{filePath})
	if len(res.Missed) != 0 {
		t.Fatalf("probe watch with live sibling missed: %v", res.Missed)
	}
	if len(res.Added) != 0 {
		t.Fatal("kernel watch was dropped despite live sibling window")
	}
	if notified != 1 {
		t.Fatalf("live sibling notification count = %d, want 1", notified)
	}
}

func TestShownFilesFollowNotifiesSubtreeOnAncestorNoticeAndSkipsUnrelated(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()
	deepDir := filepath.Join(rootA, "a", "b")
	otherDir := filepath.Join(rootA, "other", "sub")
	testutil.FailErr(t, "mkdir deep", os.MkdirAll(deepDir, 0o750))
	testutil.FailErr(t, "mkdir other", os.MkdirAll(otherDir, 0o750))
	deepPath := filepath.Join(deepDir, "one.txt")
	otherPath := filepath.Join(otherDir, "two.txt")
	secondPath := filepath.Join(rootB, "x.txt")
	testutil.FailErr(t, "write one.txt", os.WriteFile(deepPath, []byte("one"), 0o600))
	testutil.FailErr(t, "write two.txt", os.WriteFile(otherPath, []byte("two"), 0o600))
	testutil.FailErr(t, "write x.txt", os.WriteFile(secondPath, []byte("x"), 0o600))

	projects := &stubShownProjects{
		projects: map[string]*project.Project{
			"pA": {ID: "pA", Roots: []project.Root{{ID: "rA", Path: rootA, IsPrimary: true}}},
			"pB": {ID: "pB", Roots: []project.Root{{ID: "rB", Path: rootB, IsPrimary: true}}},
		},
		errs: map[string]error{},
	}
	docs := &stubShownDocs{
		docs: map[string]*editordoc.Document{
			"doc-deep":   {ID: "doc-deep", ProjectID: "pA", RootID: "rA", Path: "a/b/one.txt"},
			"doc-other":  {ID: "doc-other", ProjectID: "pA", RootID: "rA", Path: "other/sub/two.txt"},
			"doc-second": {ID: "doc-second", ProjectID: "pB", RootID: "rB", Path: "x.txt"},
		},
		errs: map[string]error{},
	}
	views := viewstate.New(nil)
	testutil.FailErr(t, "show deep", views.Replace("pA", "u1", wire.ReplaceProjectViewRequest{
		ClientID: "w1", Editor: &wire.ViewReportEditor{DocumentID: "doc-deep"},
	}))
	testutil.FailErr(t, "show other", views.Replace("pA", "u2", wire.ReplaceProjectViewRequest{
		ClientID: "w2", Editor: &wire.ViewReportEditor{DocumentID: "doc-other"},
	}))
	testutil.FailErr(t, "show second", views.Replace("pB", "u3", wire.ReplaceProjectViewRequest{
		ClientID: "w3", Editor: &wire.ViewReportEditor{DocumentID: "doc-second"},
	}))

	notified := make(map[shownFile]int)
	sf := &shownFiles{
		documents: docs,
		projects:  projects,
		views:     views,
		changed:   make(map[string]struct{}),
		notify: func(_ context.Context, root, rel string) {
			notified[shownFile{root: filepath.Clean(root), rel: rel}]++
		},
	}
	sf.set = pathnotice.New(func(string) {})
	t.Cleanup(sf.set.Close)

	sf.following.Lock()
	sf.syncFollowing(t.Context())
	sf.following.Unlock()
	if len(notified) != 3 {
		t.Fatalf("initial notifications = %+v, want 3", notified)
	}

	deepKey := shownFile{root: filepath.Clean(rootA), rel: "a/b/one.txt"}
	otherKey := shownFile{root: filepath.Clean(rootA), rel: "other/sub/two.txt"}
	secondKey := shownFile{root: filepath.Clean(rootB), rel: "x.txt"}

	// Ancestor folder notice on a/ notifies only a/b/one.txt.
	clear(notified)
	sf.mu.Lock()
	sf.changed[filepath.Join(rootA, "a")] = struct{}{}
	sf.settling = true
	sf.mu.Unlock()
	sf.settle(t.Context())
	if notified[deepKey] != 1 || notified[otherKey] != 0 || notified[secondKey] != 0 {
		t.Fatalf("grandparent notice notifications = %+v, want only %+v", notified, deepKey)
	}

	// Direct parent folder notice on a/b/ notifies only a/b/one.txt.
	clear(notified)
	sf.mu.Lock()
	sf.changed[deepDir] = struct{}{}
	sf.settling = true
	sf.mu.Unlock()
	sf.settle(t.Context())
	if notified[deepKey] != 1 || notified[otherKey] != 0 || notified[secondKey] != 0 {
		t.Fatalf("parent notice notifications = %+v, want only %+v", notified, deepKey)
	}

	// Hiding w1 drops ancestor watches for a/ and a/b/ on Follow.
	testutil.FailErr(t, "hide deep", views.Replace("pA", "u1", wire.ReplaceProjectViewRequest{ClientID: "w1"}))
	sf.following.Lock()
	sf.syncFollowing(t.Context())
	sf.following.Unlock()
	dirA := filepath.Join(rootA, "a")
	res := sf.set.Follow([]string{dirA})
	if len(res.Missed) != 0 {
		t.Fatalf("probe a/ missed: %v", res.Missed)
	}
	if len(res.Added) != 1 || res.Added[0] != dirA {
		t.Fatal("ancestor folder watch on a/ was not dropped after hiding deep file")
	}
}

func TestAncestorDirsOutsideInOrder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "proj")
	cases := []struct {
		name     string
		filePath string
		want     []string
	}{
		{
			name:     "direct child of root",
			filePath: filepath.Join(root, "notes.txt"),
			want:     []string{root},
		},
		{
			name:     "nested file lists root before deeper folders",
			filePath: filepath.Join(root, "a", "b", "c", "deep.txt"),
			want: []string{
				root,
				filepath.Join(root, "a"),
				filepath.Join(root, "a", "b"),
				filepath.Join(root, "a", "b", "c"),
			},
		},
		{
			name:     "path outside root falls back to direct parent",
			filePath: filepath.Join(filepath.Dir(root), "other", "x.txt"),
			want:     []string{filepath.Join(filepath.Dir(root), "other")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ancestorDirs(root, tc.filePath)
			if len(got) != len(tc.want) {
				t.Fatalf("ancestorDirs(%q, %q) = %v, want %v", root, tc.filePath, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("ancestorDirs(%q, %q)[%d] = %q, want %q (full=%v)", root, tc.filePath, i, got[i], tc.want[i], got)
				}
			}
		})
	}
}
