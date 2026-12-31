package app

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/pkg/api"
)

// The host's own example for observation_lines and the join from a result to
// its lines both run as SQL over the bound readers.
func TestTranscriptRelationsAnswerThroughSQL(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	sqlDB := testdbfixture.Open(t, "transcript.db")
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	st := store.NewSQL(sqlDB)
	st.SetDataDir(dir)

	handle, content, err := st.Evidence.CommitEvidenceToolOutput(ctx, "sess-coord", dir, "render_view", map[string]any{"pattern": "s"}, evidence.ToolOutput{Body: "first\nsecond"}, "", nil)
	testutil.FailErr(t, "record result", err)
	testutil.FailErr(t, "append result", st.Transcript.AppendMessages(ctx, "sess-coord", api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: content, EvidenceHandles: []string{handle},
		ToolResult: &api.ToolResult{Tool: "render_view", ToolCallID: "call-1", Content: content, Outcome: api.ToolResultOutcomeCompleted},
	}))

	b := &serveBuilder{boards: &boards.Runtime{Recall: recall.NewService(sqlDB, dir)}}
	readers := &recordrelations.Readers{}
	b.recordReaders().bindTranscript(ctx, tools.ToolContext{Identity: tools.InvocationIdentity{
		SessionID: "sess-coord", RootSessionID: "sess-coord", ProjectID: testdbseed.DefaultProjectID,
	}}, readers)
	reader, err := shell.OpenReader(ctx, shell.Invocation{
		Args: []string{"records.db"}, Broker: &appRecordsTestBroker{readers: readers}, Budget: appRecordsTestBudget{},
	})
	testutil.FailErr(t, "open reader", err)
	t.Cleanup(func() { _ = reader.Close() })
	first := func(query string) []any {
		t.Helper()
		cursor, err := reader.Execute(query, shell.Parameters{})
		testutil.FailErr(t, "run "+query, err)
		defer func() { _ = cursor.Close() }()
		row, err := cursor.Next()
		testutil.FailErr(t, "read "+query, err)
		return row
	}

	lines, ok := recordrelations.Lookup(string(recordrelations.ObservationLines))
	if !ok {
		t.Fatal("observation_lines is not in the catalog")
	}
	if row := first(lines.Example()); len(row) != len(lines.Columns) || row[0] != handle || row[4] != "first" {
		t.Errorf("host example returned %v", row)
	}
	joined := `SELECT count(*) FROM observations o JOIN observation_lines l
		ON l.handle_id = o.handle_id AND l.session_id = o.session_id WHERE o.tool = 'render_view'`
	if row := first(joined); row[0] != int64(2) {
		t.Errorf("joined lines = %v, want 2", row)
	}
	for query, want := range map[string]string{
		"line_no BETWEEN 2 AND 9": "second",
		"instr(text, 'eco') > 0":  "second",
		"line_no = 1":             "first",
	} {
		if row := first(`SELECT text FROM observation_lines WHERE handle_id = '` + handle + `' AND session_id = 'sess-coord' AND ` + query); row[0] != want {
			t.Errorf("lines where %s = %v, want %q", query, row, want)
		}
	}
}

// Two projects with folders this chat shows, hides, or no longer has attached.
// Every width shows a result by the folders its own project still has, and a
// result over several folders by the first one that is seen, without its text.
func TestResultsFollowTheFoldersOfTheirProject(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	sqlDB := testdbfixture.Open(t, "folders.db")
	st := store.NewSQL(sqlDB)
	st.SetDataDir(dir)
	const here, there = "project-here", "project-there"
	root := func(projectID, name string) string {
		return testdbseed.InsertProjectRootWithID(t, sqlDB, projectID, name, filepath.Join(dir, name))
	}
	shown, hidden := root(here, "shown"), root(here, "hidden")
	attached, detached := root(there, "attached"), root(there, "detached")
	testdbseed.InsertSession(t, sqlDB, "chat", here)
	testdbseed.InsertSession(t, sqlDB, "neighbor", here)
	testdbseed.InsertSession(t, sqlDB, "other", there)
	found := func(session string, folders ...string) string {
		t.Helper()
		var paths []any
		for _, folder := range folders {
			folder, file, named := strings.Cut(folder, "/")
			if !named {
				file = "in-" + folder + ".go"
			}
			paths = append(paths, "@"+folder+"/"+file)
		}
		handle, patched, err := st.Evidence.CommitEvidenceToolOutput(ctx, session, dir, "code_rewrite", map[string]any{"paths": paths}, evidence.ToolOutput{Body: "rewritten"}, "", nil)
		testutil.FailErr(t, "record result", err)
		testutil.FailErr(t, "append result", st.Transcript.AppendMessages(ctx, session, api.Message{
			ID: uuid.NewString(), Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: patched, EvidenceHandles: []string{handle},
			ToolResult: &api.ToolResult{Tool: "code_rewrite", ToolCallID: uuid.NewString(), Content: patched, Outcome: api.ToolResultOutcomeCompleted},
		}))
		return session + "/" + handle
	}
	type seen struct {
		root, path string
		whole      bool
	}
	whole := func(folder string) seen { return seen{folder, "in-" + folder + ".go", true} }
	part := func(folder string) seen { return seen{folder, "in-" + folder + ".go", false} }
	own := map[string]seen{found("chat", shown): whole(shown), found("chat", hidden, shown): part(shown), found("chat", shown, hidden): part(shown)}
	// One relative path in a shown and in a hidden folder is two files.
	for _, folders := range [][]string{{shown + "/same.go", hidden + "/same.go"}, {hidden + "/same.go", shown + "/same.go"}} {
		own[found("chat", folders...)] = seen{shown, "same.go", false}
	}
	found("chat", hidden)
	near := maps.Clone(own)
	near[found("neighbor", shown)] = whole(shown)
	found("neighbor", hidden)
	all := maps.Clone(near)
	all[found("other", attached)] = whole(attached)
	all[found("other", detached, attached)] = part(attached)
	found("other", detached)
	_, err := project.NewSQLRegistry(sqlDB).DetachRoot(ctx, there, detached)
	testutil.FailErr(t, "detach folder", err)

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "chat", RootSessionID: "chat", ProjectID: here},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: shown, Label: shown, Path: filepath.Join(dir, shown)}}},
	}
	b := &serveBuilder{boards: &boards.Runtime{Recall: recall.NewService(sqlDB, dir)}}
	readers := &recordrelations.Readers{}
	b.recordReaders().bindTranscript(ctx, tctx, readers)
	reach := recordrelations.Reach{Topology: recordaccess.Topology(tctx)}
	read := func(rel recordrelations.Name, equal map[string]any, scope string) []map[string]any {
		t.Helper()
		rows, _, err := readers.ReadRows(ctx, rel, recordrelations.Request{Equal: equal})
		testutil.FailErr(t, "read "+string(rel), err)
		meta, _ := recordrelations.Lookup(string(rel))
		var out []map[string]any
		filtered, _ := reach.FilterReadRows(rel, rows, recordrelations.Request{}, scope)
		for _, row := range filtered {
			named := map[string]any{}
			for i, column := range meta.Columns {
				named[column] = row.Values[i]
			}
			out = append(out, named)
		}
		return out
	}
	results, err := sqlDB.QueryContext(ctx, `SELECT session_id, handle FROM evidence_records`)
	testutil.FailErr(t, "list results", err)
	defer func() { _ = results.Close() }()
	var recorded [][2]string
	for results.Next() {
		var r [2]string
		testutil.FailErr(t, "read result", results.Scan(&r[0], &r[1]))
		recorded = append(recorded, r)
	}
	testutil.FailErr(t, "list results", results.Err())
	for scope, want := range map[string]map[string]seen{"session": own, "project": near, "all": all} {
		got := map[string]seen{}
		for _, row := range read(recordrelations.Observations, map[string]any{"scope": scope}, scope) {
			key := fmt.Sprint(row["session_id"], "/", row["handle_id"])
			place, _ := row["path"].(string)
			got[key] = seen{fmt.Sprint(row["root_id"]), place, row["complete"] == int64(1)}
			if text := fmt.Sprint(row); !got[key].whole && (row["snippet"] != nil || strings.Contains(text, hidden) || strings.Contains(text, detached)) {
				t.Errorf("scope %s: %s says what it withholds: %s", scope, key, text)
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("scope %s lists %v, want %v", scope, got, want)
		}
		for _, r := range recorded {
			lines := read(recordrelations.ObservationLines, map[string]any{"session_id": r[0], "handle_id": r[1], "scope": scope}, scope)
			if key := r[0] + "/" + r[1]; (len(lines) > 0) != want[key].whole {
				t.Errorf("scope %s: %s gives %d lines, want lines: %v", scope, key, len(lines), want[key].whole)
			}
		}
	}
}
