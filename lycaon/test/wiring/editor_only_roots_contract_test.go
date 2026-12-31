package wiring

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// agentView is everything an agent consumer derives from a chat's project roots.
type agentView struct {
	ToolRoots          []projectroot.RootRef
	ActiveRootID       string
	ConfinementRoots   []string
	ScopePaths         []string
	ActivePath         string
	PromptRows         []map[string]any
	PromptRootCount    int
	PromptActivePath   string
	Scope              project.ProjectScope
	OverlayPaths       []string
	SkillNames         []string
	MCPScope           mcp.CallScope
	TrustScanRoots     []string
	RootHistoryVersion int
}

func TestProtectedAttachmentsAppearWithoutExpandingStandingScope(t *testing.T) {
	h := BuildForTest(t)
	facts := rootfacts.Install(t)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, facts.Work)
	testutil.FailErr(t, "create session", err)
	for _, root := range facts.Protected() {
		testutil.FailErr(t, "write project policy", os.WriteFile(filepath.Join(root.Path, "AGENTS.md"), []byte("policy\n"), 0o600))
	}

	before := captureAgentView(t, h, sess)
	var attachedRoots []wire.ProjectRoot
	for _, root := range facts.Protected() {
		attached := attachRootOverHTTP(t, h, sess.ProjectID, root.Path)
		if attached.ID == "" || attached.Path != root.Path {
			t.Fatalf("%s: attached root = %+v", root.Name, attached)
		}
		attachedRoots = append(attachedRoots, attached)
	}
	after := captureAgentView(t, h, sess)
	if after.PromptRootCount != 1+len(facts.Protected()) {
		t.Fatalf("prompt roots = %+v", after.PromptRows)
	}
	for _, root := range facts.Protected() {
		found := false
		for _, row := range after.PromptRows {
			found = found || row["path"] == root.Path && row["requires_exact_approval"] == true
		}
		if !found {
			t.Errorf("prompt is missing exact-approval root %s", root.Name)
		}
	}
	if after.RootHistoryVersion <= before.RootHistoryVersion {
		t.Fatal("protected attachment changes did not advance root history")
	}
	after.PromptRows, after.PromptRootCount = before.PromptRows, before.PromptRootCount
	after.RootHistoryVersion = before.RootHistoryVersion
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("standing scope changed after attaching protected folders\nbefore: %+v\nafter:  %+v", before, after)
	}
	for _, attached := range attachedRoots {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/projects/"+sess.ProjectID+"/roots/"+attached.ID, nil)
		req.Header.Set("Authorization", "Bearer "+h.APIToken)
		w := httptest.NewRecorder()
		h.Server.ServeHTTP(w, req)
		if w.Code != http.StatusNoContent {
			t.Fatalf("detach protected root %s: status %d body %s", attached.Label, w.Code, w.Body.String())
		}
		if _, err := os.Stat(filepath.Join(attached.Path, "AGENTS.md")); err != nil {
			t.Fatalf("detach must preserve the person's files: %v", err)
		}
	}
}

func captureAgentView(t *testing.T, h *Harness, sess *wire.Session) agentView {
	t.Helper()
	ctx := t.Context()
	manager := h.Sessions.Manager
	current, err := h.Store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "reload session", err)
	tctx, err := manager.ToolContext.Build(ctx, current, "implement", inject.Machine{})
	testutil.FailErr(t, "build tool context", err)
	p, err := h.Server.Sources.Workspace.ProjectRegistry.Get(ctx, current.ProjectID)
	testutil.FailErr(t, "load project", err)

	view := agentView{
		ToolRoots:          tctx.Source.Roots,
		ActiveRootID:       tctx.Source.ActiveRootID,
		ConfinementRoots:   tools.ConfineRootsForAction(tctx),
		TrustScanRoots:     project.RootPaths(p),
		RootHistoryVersion: tctx.Source.RootHistory.Generation,
		MCPScope:           mcp.ProjectScope(p.ID, project.PrimaryRootPath(p), project.RootPaths(p)),
	}
	view.ScopePaths, err = manager.Workspace.Paths(ctx, current)
	testutil.FailErr(t, "scope paths", err)
	view.ActivePath, err = manager.Workspace.ActivePath(ctx, current)
	testutil.FailErr(t, "active path", err)
	var promptRowsErr error
	view.PromptRows, view.PromptRootCount, view.PromptActivePath, _, promptRowsErr = manager.Workspace.PromptRootRows(ctx, current)
	testutil.FailErr(t, "PromptRootRows", promptRowsErr)
	view.Scope = project.ScopeFromToolContext(current.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, view.ActivePath)
	overlay, err := project.ResolveProjectOverlay(p, current.WorkspaceRootID)
	testutil.FailErr(t, "resolve overlay", err)
	view.OverlayPaths = overlay.Paths
	loaded, _ := manager.Profiles.EffectiveSkills(ctx, p.ID, project.RootPaths(p))
	for _, skill := range loaded {
		view.SkillNames = append(view.SkillNames, skill.Name)
	}
	return view
}

func attachRootOverHTTP(t *testing.T, h *Harness, projectID, path string) wire.ProjectRoot {
	t.Helper()
	body, err := json.Marshal(wire.AttachProjectRootRequest{Path: path})
	testutil.FailErr(t, "encode attach", err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/projects/"+projectID+"/roots", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+h.APIToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("attach %s: status %d body %s", path, w.Code, w.Body.String())
	}
	var p wire.Project
	testutil.FailErr(t, "decode project", json.Unmarshal(w.Body.Bytes(), &p))
	for _, root := range p.Roots {
		if root.Path == path {
			return root
		}
	}
	t.Fatalf("attached root %s missing from response", path)
	return wire.ProjectRoot{}
}
