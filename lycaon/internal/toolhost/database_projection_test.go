package toolhost

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func exerciseDatabaseProjection(t *testing.T, ctx context.Context, f *programtest.Fixture, svc *sessionscope.Service, reg *project.SQLRegistry, sess *api.Session) {
	t.Helper()
	refs, err := svc.Roots(ctx, sess)
	testutil.FailErr(t, "refs", err)
	if len(refs) != 2 || refs[1].ID != "peer" {
		t.Fatal("fixture topology")
	}
	rows, _ := prompts.WorkspaceRootRows(refs, sess.WorkspaceRootID)
	first, second := rows[0], rows[1]
	rows[0], rows[1] = second, first
	projectRows := func(rows []map[string]any) []map[string]any {
		return svc.ProjectDatabases(ctx, sess.ID, "fixture", rows)
	}
	for i, row := range projectRows(rows) {
		c, ok := row["database_candidate"].(prompts.DatabaseCandidate)
		if !ok || c.RootID != refs[1-i].ID {
			t.Fatal("reordered row lost binding")
		}
	}
	for _, key := range []string{"id", "variable", "path", "label"} {
		bad := maps.Clone(second)
		delete(bad, key)
		if _, ok := projectRows([]map[string]any{bad})[0]["database_candidate"]; ok {
			t.Fatal("bound incomplete row", key)
		}
	}
	kick := prompts.RootsChangedKickData(projectroot.DiffRoots(nil, refs), refs, sess.WorkspaceRootID)
	svc.RefreshDatabaseRows(ctx, sess.ID, "fixture", kick)
	if _, ok := kick["after"].([]map[string]any)[1]["database_candidate"]; !ok {
		t.Fatal("current notice missing peer")
	}
	_, err = reg.DetachRoot(ctx, sess.ProjectID, refs[1].ID)
	testutil.FailErr(t, "detach", err)
	current, err := reg.AttachRoot(ctx, sess.ProjectID, project.AttachRootParams{Label: refs[1].Label, Path: refs[1].Path})
	testutil.FailErr(t, "same-name attachment", err)
	if current.Added.ID == refs[1].ID {
		t.Fatal("root id reused")
	}
	// Match every other field even when auto-allocation retired the variable.
	second["variable"] = current.Added.Variable
	svc.RefreshDatabaseRows(ctx, sess.ID, "fixture", kick)
	if _, ok := kick["after"].([]map[string]any)[1]["database_candidate"]; ok {
		t.Fatal("notice rebound to namesake")
	}
	plan := toolsurface.Compile([]string{"command"}, nil)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects()}}, RootCount: 2, SessionMode: string(sess.Mode)}, prompts.TurnProjection{ProfileID: "fixture", Plan: plan, Offered: plan.ImmediateNames()})
	testutil.FailErr(t, "recipient", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	render := func(rows []map[string]any) ([]map[string]any, string) {
		vars, err := prompts.Vars(reader, map[string]any{"workspace_roots": projectRows(rows)})
		testutil.FailErr(t, "vars", err)
		text, err := engine.Render(ctx, "partials/workspace-roots.md", vars)
		testutil.FailErr(t, "render", err)
		if strings.Contains(text, current.Added.ID) {
			t.Fatal("internal identifier escaped")
		}
		return vars["workspace_roots"].([]map[string]any), text
	}
	fresh, _, _, _ := svc.PromptRootRows(ctx, sess)
	now, _ := render(fresh)
	target, ok := now[1]["database"].(prompts.DatabaseClaim)
	if !ok || target.Operand == "" {
		t.Fatal("new peer not reachable")
	}
	old, text := render(rows)
	if old[0]["database"] != nil || old[1]["database"] == nil || strings.Contains(text, target.Operand) {
		t.Fatal("stale data rebound or independent root lost")
	}
	raw, err := f.Call(t, ctx, `sqlite3 "$db/peer.db" "select 73"`)
	testutil.FailErr(t, "obsolete peer", err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "stale refusal", json.Unmarshal([]byte(raw), &out))
	if out.Status == 0 || out.CompletedEffects != 0 || out.Refusal == nil || strings.Contains(out.Refusal.Feedback, target.Operand) || strings.Contains(out.Refusal.Feedback, current.Added.ID) {
		t.Fatalf("stale OAR %s", raw)
	}
}
