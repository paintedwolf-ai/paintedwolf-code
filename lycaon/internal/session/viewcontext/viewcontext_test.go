package viewcontext

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/viewstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type fakeViews struct {
	reports []viewstate.Report
	person  string
}

func (f *fakeViews) Visible(_, personID string) []viewstate.Report {
	f.person = personID
	return f.reports
}

type fakeEditors struct {
	byDocument map[string]api.ViewEditor
	shown      []ShownEditor
}

func (f *fakeEditors) VisibleEditors(_ context.Context, _ string, _ sourcebranch.ID, _ string, shown []ShownEditor) ([]api.ViewEditor, error) {
	f.shown = shown
	var out []api.ViewEditor
	for _, s := range shown {
		if e, ok := f.byDocument[s.DocumentID]; ok {
			out = append(out, e)
		}
	}
	return out, nil
}

type fakeStore struct{ patched map[string]api.ViewContext }

func (s *fakeStore) PatchMessageViewContext(_ context.Context, _, messageID string, view api.ViewContext) (api.Message, error) {
	s.patched[messageID] = view
	return api.Message{ID: messageID, SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{}, View: &view}, Seq: int64(len(s.patched))}, nil
}

var (
	primary = "11111111-1111-1111-1111-111111111111"
	docs    = "22222222-2222-2222-2222-222222222222"
	outside = "33333333-3333-3333-3333-333333333333"
	scope   = Scope{Roots: []projectroot.RootRef{{ID: primary, IsPrimary: true}, {ID: docs, Label: "docs"}}}
)

func coordinator() *api.Session {
	return &api.Session{ID: "s", ProjectID: "p", AgentType: "coordinator"}
}

func prompt(id, author string, view *api.ViewContext) api.Message {
	msg := api.Message{ID: id, Role: api.MessageRoleUser, AuthorPersonID: author}
	if view != nil {
		msg.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{}, View: view}
	}
	return msg
}

type fixture struct {
	m       *Service
	views   *fakeViews
	editors *fakeEditors
	store   *fakeStore
}

func newFixture(reports ...viewstate.Report) fixture {
	f := fixture{views: &fakeViews{reports: reports}, editors: &fakeEditors{byDocument: map[string]api.ViewEditor{}}, store: &fakeStore{patched: map[string]api.ViewContext{}}}
	f.m = New(f.store)
	f.m.SetSources(f.views, f.editors)
	return f
}

func report(client string, view api.ReplaceProjectViewRequest) viewstate.Report {
	view.ClientID = client
	return viewstate.Report{ClientID: client, View: view}
}

func noView() api.ViewContext {
	return api.ViewContext{Editors: []api.ViewEditor{}, Diffs: []api.ViewPath{}, Findings: []api.ViewFinding{}}
}

func TestRecordGathersEveryVisibleSurfaceInWindowOrder(t *testing.T) {
	selection := &api.ViewSelection{StartLine: 4, EndLine: 9}
	f := newFixture(
		report("window:a", api.ReplaceProjectViewRequest{
			Editor: &api.ViewReportEditor{DocumentID: "doc-guide"},
			Folder: &api.ViewReportPath{RootID: docs, Path: "api"},
			Search: &api.ViewReportSearch{Query: "LegacyToken", Hit: &api.ViewReportLocation{RootID: primary, Path: "auth.go", Line: 12}},
		}),
		report("window:b", api.ReplaceProjectViewRequest{
			Diff:     &api.ViewReportPath{RootID: primary, Path: "login.go"},
			Folder:   &api.ViewReportPath{RootID: primary, Path: "older"},
			Findings: []api.ViewReportFinding{{Fingerprint: "fp", RuleID: "go.sqli", Level: api.FindingLevelHigh, Location: &api.ViewReportLocation{RootID: primary, Path: "db.go", Line: 3}}},
		}),
	)
	f.editors.byDocument["doc-guide"] = api.ViewEditor{FileID: "file-guide", RootID: docs, Path: "guide.md", Unsaved: true, Selection: selection}

	got := f.m.Record(t.Context(), coordinator(), scope, "u1", []api.Message{prompt("u1", "alex", nil)})

	want := api.ViewContext{
		Editors:  []api.ViewEditor{{RootID: docs, Path: "guide.md", DisplayPath: "@docs/guide.md", Unsaved: true, Selection: selection}},
		Diffs:    []api.ViewPath{{RootID: primary, Path: "login.go", DisplayPath: "login.go"}},
		Folder:   &api.ViewPath{RootID: docs, Path: "api", DisplayPath: "@docs/api"},
		Search:   &api.ViewSearch{Query: "LegacyToken", Hit: &api.ViewLocation{RootID: primary, Path: "auth.go", DisplayPath: "auth.go", Line: 12}},
		Findings: []api.ViewFinding{{Fingerprint: "fp", RuleID: "go.sqli", Level: api.FindingLevelHigh, Location: &api.ViewLocation{RootID: primary, Path: "db.go", DisplayPath: "db.go", Line: 3}}},
	}
	if !reflect.DeepEqual(f.store.patched["u1"], want) || got[0].SourceContext == nil || got[0].SourceContext.View == nil || !reflect.DeepEqual(*got[0].SourceContext.View, want) {
		t.Fatalf("recorded %+v\nwant     %+v", f.store.patched["u1"], want)
	}
	if f.views.person != "alex" || !reflect.DeepEqual(f.editors.shown, []ShownEditor{{ClientID: "window:a", DocumentID: "doc-guide"}}) {
		t.Fatalf("read the view of %q with editors %+v; want the sender's windows", f.views.person, f.editors.shown)
	}
}

func TestRecordDisplaysPathsRelativeToSessionFolder(t *testing.T) {
	f := newFixture(report("window:a", api.ReplaceProjectViewRequest{
		Editor: &api.ViewReportEditor{DocumentID: "doc-guide"},
		Diff:   &api.ViewReportPath{RootID: primary, Path: "login.go"},
		Folder: &api.ViewReportPath{RootID: docs, Path: "api"},
		Search: &api.ViewReportSearch{Query: "LegacyToken", Hit: &api.ViewReportLocation{RootID: primary, Path: "auth.go", Line: 12}},
	}))
	f.editors.byDocument["doc-guide"] = api.ViewEditor{RootID: docs, Path: "guide.md"}
	nonPrimaryActive := Scope{
		Roots:        []projectroot.RootRef{{ID: primary, Label: "app", IsPrimary: true}, {ID: docs, Label: "docs"}},
		ActiveRootID: docs,
	}
	f.m.Record(t.Context(), coordinator(), nonPrimaryActive, "u1", []api.Message{prompt("u1", "alex", nil)})
	got := f.store.patched["u1"]
	if len(got.Editors) != 1 || got.Editors[0].DisplayPath != "guide.md" ||
		len(got.Diffs) != 1 || got.Diffs[0].DisplayPath != "@app/login.go" ||
		got.Folder == nil || got.Folder.DisplayPath != "api" ||
		got.Search == nil || got.Search.Hit == nil || got.Search.Hit.DisplayPath != "@app/auth.go" {
		t.Fatalf("session-folder view paths = %+v", got)
	}
}

func TestRecordKeepsTheRootsTheSessionCanName(t *testing.T) {
	withOutside := scope
	withOutside.Outside = projectroot.OutsideRef(outside)
	cases := []struct {
		name  string
		scope Scope
		want  func(*api.ViewContext)
	}{
		{"files beyond every root", withOutside, func(v *api.ViewContext) {
			v.Editors = []api.ViewEditor{{FileID: "file-out", RootID: outside, Path: "notes/x.go", DisplayPath: projectroot.OutsideAbs("notes/x.go")}}
			v.Diffs = []api.ViewPath{{RootID: outside, Path: "notes/y.go", DisplayPath: projectroot.OutsideAbs("notes/y.go")}}
			v.Folder = &api.ViewPath{RootID: outside, Path: "notes", DisplayPath: projectroot.OutsideAbs("notes")}
			v.Search.Hit = &api.ViewLocation{RootID: outside, Path: "notes/z.go", DisplayPath: projectroot.OutsideAbs("notes/z.go")}
		}},
		{"a root the session lacks", scope, func(*api.ViewContext) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(report("window:a", api.ReplaceProjectViewRequest{
				Editor: &api.ViewReportEditor{DocumentID: "doc-out"},
				Diff:   &api.ViewReportPath{RootID: outside, Path: "notes/y.go"},
				Folder: &api.ViewReportPath{RootID: outside, Path: "notes"},
				Search: &api.ViewReportSearch{Query: "q", Hit: &api.ViewReportLocation{RootID: outside, Path: "notes/z.go"}},
			}))
			f.editors.byDocument["doc-out"] = api.ViewEditor{FileID: "file-out", RootID: outside, Path: "notes/x.go"}
			f.m.Record(t.Context(), coordinator(), tc.scope, "u1", []api.Message{prompt("u1", "alex", nil)})
			want := noView()
			want.Search = &api.ViewSearch{Query: "q"}
			tc.want(&want)
			if got := f.store.patched["u1"]; !reflect.DeepEqual(got, want) {
				t.Fatalf("recorded %+v\nwant     %+v", got, want)
			}
		})
	}
}

func TestRecordKeepsEveryViewAndTheEndOfOne(t *testing.T) {
	folder := viewstate.Report{ClientID: "w", View: api.ReplaceProjectViewRequest{ClientID: "w", Folder: &api.ViewReportPath{RootID: primary, Path: "a"}}}
	shown := noView()
	shown.Folder = &api.ViewPath{RootID: primary, Path: "a", DisplayPath: "a"}
	nothing := noView()
	cases := []struct {
		name     string
		previous *api.ViewContext
		reports  []viewstate.Report
		want     *api.ViewContext
	}{
		{"nothing in view, nothing seen", nil, nil, nil},
		{"unchanged", &shown, []viewstate.Report{folder}, &shown},
		{"cleared after a recorded view", &shown, nil, &nothing},
		{"still clear", &nothing, nil, nil},
		{"shown after clearing", &nothing, []viewstate.Report{folder}, &shown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(tc.reports...)
			history := []api.Message{prompt("u1", "alex", tc.previous), {ID: "a1", Role: api.MessageRoleAssistant}, prompt("u2", "alex", nil)}
			f.m.Record(t.Context(), coordinator(), scope, "u2", history)
			got, recorded := f.store.patched["u2"]
			if tc.want == nil && recorded || tc.want != nil && (!recorded || !reflect.DeepEqual(got, *tc.want)) {
				t.Fatalf("recorded %v %+v; want %+v", recorded, got, tc.want)
			}
		})
	}
}

func TestRecordBoundsEachList(t *testing.T) {
	var findings []api.ViewReportFinding
	// Include duplicate of "0" before filling beyond MaxItems to confirm distinctness + order.
	findings = append(findings,
		api.ViewReportFinding{Fingerprint: "0", RuleID: "r", Level: api.FindingLevelInfo},
		api.ViewReportFinding{Fingerprint: "0", RuleID: "r", Level: api.FindingLevelInfo},
	)
	for i := 1; i < MaxItems+3; i++ {
		findings = append(findings, api.ViewReportFinding{Fingerprint: fmt.Sprint(i), RuleID: "r", Level: api.FindingLevelInfo})
	}
	var reports []viewstate.Report
	reports = append(reports, report("w-findings", api.ReplaceProjectViewRequest{Findings: findings}))
	// Include invalid root, duplicate, and >MaxItems distinct valid diffs.
	reports = append(reports, report("w-diff-bad", api.ReplaceProjectViewRequest{Diff: &api.ViewReportPath{RootID: "unknown-root", Path: "bad.go"}}))
	reports = append(reports, report("w-diff-0a", api.ReplaceProjectViewRequest{Diff: &api.ViewReportPath{RootID: primary, Path: "d0.go"}}))
	reports = append(reports, report("w-diff-0b", api.ReplaceProjectViewRequest{Diff: &api.ViewReportPath{RootID: primary, Path: "d0.go"}}))
	for i := 1; i < MaxItems+3; i++ {
		reports = append(reports, report(fmt.Sprintf("w-diff-%d", i), api.ReplaceProjectViewRequest{Diff: &api.ViewReportPath{RootID: primary, Path: fmt.Sprintf("d%d.go", i)}}))
	}
	// The same for editors and worker files: one repeated, one of an unknown root or worker.
	const workspace = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	editors := map[string]api.ViewEditor{"bad": {RootID: "unknown-root", Path: "bad.go"}, "again": {RootID: primary, Path: "e0.go"}}
	surface := func(client, document, key, path string) viewstate.Report {
		return report(client, api.ReplaceProjectViewRequest{
			Editor:  &api.ViewReportEditor{DocumentID: document},
			Preview: &api.ViewReportPreview{WorkspaceKey: key, Incarnation: "inc", RootID: primary, Path: path},
		})
	}
	reports = append(reports, surface("w-bad", "bad", "unknown-worker", "bad.go"))
	for i := range MaxItems + 3 {
		document := fmt.Sprintf("doc-%d", i)
		editors[document] = api.ViewEditor{RootID: primary, Path: fmt.Sprintf("e%d.go", i)}
		reports = append(reports, surface("w-"+document, document, workspace, fmt.Sprintf("p%d.go", i)))
		if i == 0 {
			reports = append(reports, surface("w-again", "again", workspace, "p0.go"))
		}
	}
	f := newFixture(reports...)
	f.editors.byDocument = editors
	f.m.SetWorkerWorkspaces(&fakeWorkerWorkspaces{descs: []WorkerDescriptor{{
		WorkspaceKey: workspace, WorkerName: "worker", Ready: true, Incarnation: "inc",
		Roots: []projectroot.RootRef{{ID: primary, IsPrimary: true}},
	}}})
	f.m.Record(t.Context(), coordinator(), scope, "u1", []api.Message{prompt("u1", "alex", nil)})
	patched := f.store.patched["u1"]
	if got := patched.Editors; len(got) != MaxItems || got[0].Path != "e0.go" || got[MaxItems-1].Path != fmt.Sprintf("e%d.go", MaxItems-1) {
		t.Fatalf("editors = %+v; want first %d distinct valid entries", got, MaxItems)
	}
	if got := patched.WorkerFiles; len(got) != MaxItems || got[0].Path != "p0.go" || got[MaxItems-1].Path != fmt.Sprintf("p%d.go", MaxItems-1) {
		t.Fatalf("worker files = %+v; want first %d distinct valid entries", got, MaxItems)
	}
	if got := patched.Findings; len(got) != MaxItems || got[0].Fingerprint != "0" || got[MaxItems-1].Fingerprint != fmt.Sprint(MaxItems-1) {
		t.Fatalf("findings = %+v; want first %d distinct entries", got, MaxItems)
	}
	if got := patched.Diffs; len(got) != MaxItems || got[0].Path != "d0.go" || got[MaxItems-1].Path != fmt.Sprintf("d%d.go", MaxItems-1) {
		t.Fatalf("diffs = %+v; want first %d distinct valid entries", got, MaxItems)
	}
}

func TestRecordSkipsTurnsWithoutASenderView(t *testing.T) {
	worker := coordinator()
	worker.ParentSessionID = "parent"
	folder := report("w", api.ReplaceProjectViewRequest{Folder: &api.ViewReportPath{RootID: primary, Path: "a"}})
	cases := []struct {
		name    string
		sess    *api.Session
		opening string
		history []api.Message
	}{
		{"worker child", worker, "u1", []api.Message{prompt("u1", "alex", nil)}},
		{"not a coordinator", &api.Session{ID: "s", AgentType: "explore"}, "u1", []api.Message{prompt("u1", "alex", nil)}},
		{"continuation", coordinator(), "", []api.Message{prompt("u1", "alex", nil)}},
		{"host-authored prompt", coordinator(), "u1", []api.Message{prompt("u1", "", nil)}},
		{"already recorded", coordinator(), "u1", []api.Message{prompt("u1", "alex", &api.ViewContext{})}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(folder)
			f.m.Record(t.Context(), tc.sess, scope, tc.opening, tc.history)
			if len(f.store.patched) != 0 {
				t.Fatalf("recorded %+v", f.store.patched)
			}
		})
	}
}

type fakeWorkerWorkspaces struct {
	descs []WorkerDescriptor
	calls int
}

func (f *fakeWorkerWorkspaces) Descriptors(_ context.Context, _, _, _ string) ([]WorkerDescriptor, error) {
	f.calls++
	return f.descs, nil
}

func TestRecordIncludesValidWorkerFilesAndFolderWithMultiRootDisplayPath(t *testing.T) {
	const wsA = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const wsB = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const capR1 = "11111111-1111-1111-1111-111111111111"
	const capR2 = "22222222-2222-2222-2222-222222222222"

	selA := &api.ViewSelection{StartLine: 10, EndLine: 20}
	selB := &api.ViewSelection{StartLine: 5, EndLine: 5, Cursor: true}
	f := newFixture(
		report("w:recent", api.ReplaceProjectViewRequest{
			Preview: &api.ViewReportPreview{WorkspaceKey: wsA, Incarnation: "inc-a", RootID: capR2, Path: "src/config.ts", Selection: selA},
			Folder:  &api.ViewReportPath{RootID: capR1, Path: "src/api", WorkspaceKey: wsA, Incarnation: "inc-a"},
		}),
		report("w:older", api.ReplaceProjectViewRequest{
			Preview: &api.ViewReportPreview{WorkspaceKey: wsB, Incarnation: "inc-b", RootID: capR1, Path: "src/main.ts", Selection: selB},
		}),
	)
	ww := &fakeWorkerWorkspaces{
		descs: []WorkerDescriptor{
			{
				WorkspaceKey: wsA,
				WorkerName:   "worker-a",
				Ready:        true,
				Incarnation:  "inc-a",
				Roots: []projectroot.RootRef{
					{ID: capR1, Label: "R1", IsPrimary: true},
					{ID: capR2, Label: "R2"},
				},
			},
			{
				WorkspaceKey: wsB,
				WorkerName:   "worker-b",
				Ready:        true,
				Incarnation:  "inc-b",
				Roots:        []projectroot.RootRef{{ID: capR1, Label: "R1", IsPrimary: true}},
			},
		},
	}
	f.m.SetWorkerWorkspaces(ww)

	f.m.Record(t.Context(), coordinator(), scope, "u1", []api.Message{prompt("u1", "alex", nil)})

	if ww.calls != 1 {
		t.Fatalf("Descriptors calls = %d; want 1", ww.calls)
	}
	got, ok := f.store.patched["u1"]
	if !ok {
		t.Fatal("preview-only view context was not recorded")
	}
	wantFiles := []api.ViewWorkerFile{
		{WorkspaceKey: wsA, WorkerName: "worker-a", RootID: capR2, Path: "src/config.ts", DisplayPath: "@R2/src/config.ts", Selection: selA},
		{WorkspaceKey: wsB, WorkerName: "worker-b", RootID: capR1, Path: "src/main.ts", DisplayPath: "src/main.ts", Selection: selB},
	}
	if !reflect.DeepEqual(got.WorkerFiles, wantFiles) {
		t.Fatalf("worker_files = %+v\nwant         %+v", got.WorkerFiles, wantFiles)
	}
	wantFolder := &api.ViewPath{RootID: capR1, Path: "src/api", DisplayPath: "src/api", WorkspaceKey: wsA, WorkerName: "worker-a"}
	if !reflect.DeepEqual(got.Folder, wantFolder) {
		t.Fatalf("folder = %+v\nwant   %+v", got.Folder, wantFolder)
	}
}

func TestRecordDropsForeignStaleClearedUnownedAndWorkerDiffPlaces(t *testing.T) {
	const wsMember = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const wsCleared = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const wsForeign = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	const unownedRoot = "99999999-9999-9999-9999-999999999999"

	workerScope := scope
	workerScope.WorkerWorkspaces = []WorkerDescriptor{
		{
			WorkspaceKey: wsMember,
			WorkerName:   "worker-a",
			Ready:        true,
			Incarnation:  "inc-current",
			Roots:        []projectroot.RootRef{{ID: primary, Label: "R1", IsPrimary: true}},
		},
		{
			WorkspaceKey: wsCleared,
			WorkerName:   "worker-cleared",
			Ready:        false,
			Incarnation:  "",
			Roots:        []projectroot.RootRef{{ID: primary, Label: "R1", IsPrimary: true}},
		},
	}

	f := newFixture(
		report("w:foreign", api.ReplaceProjectViewRequest{
			Preview: &api.ViewReportPreview{WorkspaceKey: wsForeign, Incarnation: "inc-x", RootID: primary, Path: "src/secret.ts"},
			Folder:  &api.ViewReportPath{RootID: primary, Path: "src", WorkspaceKey: wsForeign, Incarnation: "inc-x"},
			Diff:    &api.ViewReportPath{RootID: primary, Path: "src/a.ts", WorkspaceKey: wsMember, Incarnation: "inc-current"},
		}),
		report("w:stale", api.ReplaceProjectViewRequest{
			Preview: &api.ViewReportPreview{WorkspaceKey: wsMember, Incarnation: "inc-stale", RootID: primary, Path: "src/old.ts"},
			Folder:  &api.ViewReportPath{RootID: primary, Path: "src", WorkspaceKey: wsMember, Incarnation: "inc-stale"},
		}),
		report("w:cleared", api.ReplaceProjectViewRequest{
			Preview: &api.ViewReportPreview{WorkspaceKey: wsCleared, Incarnation: "inc-old", RootID: primary, Path: "src/evicted.ts"},
		}),
		report("w:unowned-root", api.ReplaceProjectViewRequest{
			Preview: &api.ViewReportPreview{WorkspaceKey: wsMember, Incarnation: "inc-current", RootID: unownedRoot, Path: "src/escape.ts"},
		}),
	)

	f.m.Record(t.Context(), coordinator(), workerScope, "u1", []api.Message{prompt("u1", "alex", nil)})
	if len(f.store.patched) != 0 {
		t.Fatalf("all invalid worker places should be dropped, recorded %+v", f.store.patched["u1"])
	}
}

func TestBuildDropsReplacedPreviewAndKeepsLivePlaces(t *testing.T) {
	const wsReplaced = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const wsLive = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"

	workerScope := scope
	workerScope.WorkerWorkspaces = []WorkerDescriptor{
		{
			WorkspaceKey: wsReplaced,
			WorkerName:   "worker-a",
			Ready:        true,
			Incarnation:  "inc-2",
			Roots:        []projectroot.RootRef{{ID: primary, Label: "R1", IsPrimary: true}},
		},
		{
			WorkspaceKey: wsLive,
			WorkerName:   "worker-b",
			Ready:        true,
			Incarnation:  "inc-b",
			Roots:        []projectroot.RootRef{{ID: primary, Label: "R1", IsPrimary: true}},
		},
	}

	f := newFixture(
		report("w:stale-preview", api.ReplaceProjectViewRequest{
			Preview: &api.ViewReportPreview{WorkspaceKey: wsReplaced, Incarnation: "inc-1", RootID: primary, Path: "src/config.ts"},
			Folder:  &api.ViewReportPath{RootID: primary, Path: "src"},
		}),
		report("w:live-preview", api.ReplaceProjectViewRequest{
			Preview: &api.ViewReportPreview{WorkspaceKey: wsLive, Incarnation: "inc-b", RootID: primary, Path: "src/other.ts"},
		}),
	)

	f.m.Record(t.Context(), coordinator(), workerScope, "u1", []api.Message{prompt("u1", "alex", nil)})
	got, ok := f.store.patched["u1"]
	if !ok {
		t.Fatal("Record did not patch u1; want live folder and live worker file preserved")
	}
	wantFiles := []api.ViewWorkerFile{
		{WorkspaceKey: wsLive, WorkerName: "worker-b", RootID: primary, Path: "src/other.ts", DisplayPath: "src/other.ts"},
	}
	if !reflect.DeepEqual(got.WorkerFiles, wantFiles) {
		t.Fatalf("worker_files = %+v; want %+v", got.WorkerFiles, wantFiles)
	}
	wantFolder := &api.ViewPath{RootID: primary, Path: "src", DisplayPath: "src"}
	if !reflect.DeepEqual(got.Folder, wantFolder) {
		t.Fatalf("folder = %+v; want %+v", got.Folder, wantFolder)
	}
}
