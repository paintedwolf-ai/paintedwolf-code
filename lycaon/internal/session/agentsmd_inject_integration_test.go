//go:build integration

package session_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		testutil.FailErr(t, "MkdirAll", err)
	}
	entries, err := os.ReadDir(src)
	testutil.FailErr(t, "ReadDir", err)
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		if entry.IsDir() {
			copyDir(t, srcPath, dstPath)
			continue
		}
		data, err := os.ReadFile(srcPath)
		testutil.FailErr(t, "ReadFile", err)
		if err := os.WriteFile(dstPath, data, 0o644); err != nil {
			testutil.FailErr(t, "WriteFile", err)
		}
	}
}

func TestSessionWarmIncludesAgentsMDIndex(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := context.Background()
	moduleRoot := configlayout.FindModuleRoot()
	fixture := filepath.Join(moduleRoot, "internal", "governance", "testdata", "agentsmd", "monorepo")
	projectDir := filepath.Join(t.TempDir(), "project")
	copyDir(t, fixture, projectDir)
	policyPath := filepath.Join(projectDir, "AGENTS.md")
	const firstPolicy = "Apply the first scoped guidance marker."
	const freshPolicy = "Apply the refreshed scoped guidance marker."
	testutil.FailErr(t, "write initial guidance", os.WriteFile(policyPath, []byte(firstPolicy), 0o644))

	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: ".",
		Text:    "ok",
	}}}))
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	wirePromptTestManager(t, mgr)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{
		ModuleRoot: moduleRoot,
	}))

	// AGENTS.md follows the project trust switch.
	projectID := session.RegisterProjectContextForTest(t, mgr, store.DB(), projectDir)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectID)
	testutil.FailErr(t, "create session", err)
	sess.WorkspacePath = projectDir
	mgr.Coordinator.PolicyIndex.Warm(t.Context(), sess)

	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "hello"); err != nil {
		testutil.FailErr(t, "Prompt", err)
	}
	firstRequestCount := len(rec.AllRequests())
	testutil.FailErr(t, "edit guidance between requests", os.WriteFile(policyPath, []byte(freshPolicy), 0o644))
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "continue"); err != nil {
		testutil.FailErr(t, "second Prompt", err)
	}
	reqs := rec.AllRequests()
	if len(reqs) == 0 {
		t.Fatal("expected LLM request")
	}
	var firstIndex string
	var firstRevision, freshRevision string
	for i, req := range reqs {
		var index string
		var guidance strings.Builder
		for _, msg := range req.Messages {
			if msg.Role == api.MessageRoleSystem {
				guidance.WriteString(msg.Content)
			}
			if strings.Contains(msg.Content, "Available AGENTS.md files") {
				index = msg.Content
				if !msg.ContextPinned {
					t.Fatal("index is not pinned")
				}
			}
		}
		want, absent := firstPolicy, freshPolicy
		if i >= firstRequestCount {
			want, absent = freshPolicy, firstPolicy
		}
		if !strings.Contains(guidance.String(), want) || strings.Contains(guidance.String(), absent) {
			t.Fatalf("request %d did not carry only the current guidance", i)
		}
		var revision string
		for _, file := range mgr.Coordinator.PolicyIndex.ManifestFor(req.Messages).Files {
			if file.Path == "AGENTS.md" {
				revision = file.Digest
			}
		}
		if revision == "" {
			t.Fatalf("request %d lost its delivered policy revision", i)
		}
		if i < firstRequestCount {
			firstRevision = revision
		} else {
			freshRevision = revision
		}
		if index == "" {
			t.Fatalf("request %d lost index", i)
		}
		if i == 0 {
			firstIndex = index
		} else if index != firstIndex {
			t.Fatal("index changed across requests")
		}
	}
	if firstRevision == "" || freshRevision == "" || firstRevision == freshRevision {
		t.Fatal("guidance edit did not produce a new delivered revision")
	}
	combined := strings.Builder{}
	for _, msg := range reqs[0].Messages {
		if msg.Role == api.MessageRoleSystem {
			combined.WriteString(msg.Content)
			combined.WriteByte('\n')
		}
	}
	out := combined.String()
	if !strings.Contains(out, "Available AGENTS.md files") {
		t.Fatalf("missing AGENTS.md index inject:\n%s", out)
	}
	if !strings.Contains(out, "`lycaon/AGENTS.md`") {
		t.Fatalf("missing nested index path:\n%s", out)
	}
}

func TestManagerEffectiveLimitsUsesProjectOverlay(t *testing.T) {
	projectDir := t.TempDir()
	limitsPath := settingsoverlay.ProjectOverlayPath(projectDir, settingsoverlay.BasenameLimits)
	if err := os.MkdirAll(filepath.Dir(limitsPath), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	overlay := settings.SessionLimits{MaxIterations: 2, SpendCeilingEnabled: true, SessionSpendCeilingUSD: 1}
	data, err := yaml.Marshal(overlay)
	testutil.FailErr(t, "yaml.Marshal failed", err)
	if err := os.WriteFile(limitsPath, data, 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	limitsStore, err := settings.NewLimitsStoreAt(filepath.Join(t.TempDir(), "global-limits.yaml"))
	testutil.FailErr(t, "settings.NewLimitsStoreAt failed", err)
	device := settings.DefaultSessionLimits()
	device.MaxIterations = 99
	device.SpendCeilingEnabled = true
	device.SessionSpendCeilingUSD = 10
	testutil.FailErr(t, "set device limits", limitsStore.PutGlobal(device))

	persistence := storetest.New(t)
	mgr := session.NewHost(persistence, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}},
	}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.Limits.SetProvider(settings.ProjectLimitsAdapter{Store: limitsStore})

	projectID := session.RegisterProjectContextForTest(t, mgr, persistence.DB(), projectDir)
	sess := &api.Session{ProjectID: projectID, WorkspacePath: projectDir}
	limits, err := mgr.Limits.Effective(t.Context(), sess)
	testutil.FailErr(t, "session limits", err)
	if limits.MaxIterations != device.MaxIterations {
		t.Fatalf("project changed device iteration limit from %d to %d", device.MaxIterations, limits.MaxIterations)
	}
	if !limits.SpendCeilingEnabled || limits.SessionSpendCeilingUSD != overlay.SessionSpendCeilingUSD {
		t.Fatalf("effective spend ceiling = %v (enabled %t), want project limit %v", limits.SessionSpendCeilingUSD, limits.SpendCeilingEnabled, overlay.SessionSpendCeilingUSD)
	}
}

func TestManagerEffectiveLimitsWithoutProviderUsesStaticCfg(t *testing.T) {
	cfg := settings.DefaultSessionLimits()
	cfg.MaxIterations = 7
	mgr := session.NewHost(storetest.New(t, testdbseed.DefaultProjectID), session.Models{Client: nil, Provider: nil, Limits: cfg, Cost: nil}, toolstest.NewRegistry())
	sess := &api.Session{WorkspacePath: t.TempDir()}
	limits, err := mgr.Limits.Effective(t.Context(), sess)
	testutil.FailErr(t, "session limits", err)
	if limits.MaxIterations != 7 {
		t.Fatalf("max_iterations = %d want 7", limits.MaxIterations)
	}
	_ = context.Background()
}
