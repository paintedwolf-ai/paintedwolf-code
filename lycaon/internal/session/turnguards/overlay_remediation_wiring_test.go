package turnguards

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

type overlayFormatRuleEvaluator struct {
	err error
}

func (e overlayFormatRuleEvaluator) Evaluate(context.Context, rules.EvalContext) (*rules.RuleOutcome, error) {
	return nil, e.err
}

type overlayWiringWorkspace struct {
	roots         []projectroot.RootRef
	rootsErr      error
	settingsRoots []string
}

func (w overlayWiringWorkspace) ActivePath(_ context.Context, _ *api.Session) (string, error) {
	if len(w.roots) == 0 {
		return "", nil
	}
	return w.roots[0].Path, nil
}

func (w overlayWiringWorkspace) SettingsPath(_ context.Context, _ *api.Session) string {
	if len(w.settingsRoots) == 0 {
		return ""
	}
	return w.settingsRoots[0]
}

func (w overlayWiringWorkspace) RootCount(_ context.Context, _ *api.Session) int {
	return len(w.roots)
}

func (w overlayWiringWorkspace) SettingsRoots(_ context.Context, _ *api.Session) []string {
	return append([]string(nil), w.settingsRoots...)
}

func (w overlayWiringWorkspace) Roots(_ context.Context, _ *api.Session) ([]projectroot.RootRef, error) {
	if w.rootsErr != nil {
		return nil, w.rootsErr
	}
	return append([]projectroot.RootRef(nil), w.roots...), nil
}

type overlayAuthoritylessWorkspace struct {
	settingsRoots []string
}

func (w overlayAuthoritylessWorkspace) ActivePath(context.Context, *api.Session) (string, error) {
	return "", nil
}

func (w overlayAuthoritylessWorkspace) SettingsPath(context.Context, *api.Session) string {
	if len(w.settingsRoots) == 0 {
		return ""
	}
	return w.settingsRoots[0]
}

func (w overlayAuthoritylessWorkspace) RootCount(context.Context, *api.Session) int {
	return len(w.settingsRoots)
}

func (w overlayAuthoritylessWorkspace) SettingsRoots(context.Context, *api.Session) []string {
	return append([]string(nil), w.settingsRoots...)
}

func newRealOverlayMetadata(t *testing.T) (*toolexecution.Metadata, *toolschema.Config) {
	t.Helper()
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "load bundled tool schemas", err)
	reg := tools.NewDefaultRegistry()
	noop := func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil }
	for name := range schemas.Tools {
		if _, ok := toolcontract.Lookup(name); !ok {
			continue
		}
		testutil.FailErr(t, "register bundled tool "+name, reg.Register(name, noop))
	}
	executor := toolexecution.NewExecutor(nil, reg, "implement")
	executor.Metadata.SetToolSchemas(schemas)
	return executor.Metadata, schemas
}

func newOverlayPolicyService(ws Workspace, meta *toolexecution.Metadata) *Service {
	svc := New(nil, policyfacts.New(nil), nil, policyfeedback.New(), nil, nil, ws, nil, nil, nil, profiles.New(nil, nil, nil), nil)
	svc.SetToolMetadata(meta)
	svc.SetRules(overlayFormatRuleEvaluator{err: settingsoverlay.ErrFormatInvalid})
	return svc
}

// Exercises the real toolexecution.Metadata + turnguards.Service.Policy() +
// toolpolicy.Engine wiring across legitimate overlay repair, multi-target
// denial, and missing or failing workspace/schema authority.
func TestOverlayRemediationRealCatalogAndSessionWiring(t *testing.T) {
	primary := t.TempDir()
	secondary := t.TempDir()
	outside := t.TempDir()
	meta, schemas := newRealOverlayMetadata(t)

	ws := overlayWiringWorkspace{
		roots: []projectroot.RootRef{
			{ID: "r-primary", Label: "primary", Path: primary, IsPrimary: true},
			{ID: "r-secondary", Label: "secondary", Path: secondary},
		},
		settingsRoots: []string{primary, secondary},
	}
	eng := newOverlayPolicyService(ws, meta).Policy()
	sess := &api.Session{ID: "s-overlay-wiring", WorkspacePath: primary, WorkspaceRootID: "r-primary"}

	// Legitimate single- and multi-target repairs across schema-declared mutating tools.
	for _, name := range settingsoverlay.FormatGatedFiles() {
		rel := settingsoverlay.Rel(name)
		absPrimary := settingsoverlay.ProjectOverlayPath(primary, name)
		absSecondary := settingsoverlay.ProjectOverlayPath(secondary, name)
		for _, tool := range []string{toolcontract.ToolWrite, toolcontract.ToolEdit, toolcontract.ToolReplaceLines, toolcontract.ToolJqEdit} {
			for _, target := range []string{rel, "./" + rel, absPrimary, absSecondary} {
				if err := eng.EvaluateInvoke(t.Context(), sess, tool, map[string]any{"path": target}); err != nil {
					t.Fatalf("real wiring denied legitimate %s repair of %s: %v", tool, target, err)
				}
			}
		}
	}

	relFormat := settingsoverlay.Rel(settingsoverlay.FormatFileName)
	relIgnores := settingsoverlay.Rel(settingsoverlay.BasenameIgnores)
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolCodeRewrite, map[string]any{"paths": []any{relFormat, relIgnores}}); err != nil {
		t.Fatalf("real wiring denied multi-target code_rewrite on gated overlay files: %v", err)
	}

	// Multi-target, ungated, outside, and symlink targets must deny.
	symlinkDir := filepath.Join(primary, ".paintedwolf")
	testutil.FailErr(t, "mkdir overlay dir", os.MkdirAll(symlinkDir, 0o755))
	outsideTarget := filepath.Join(outside, "escaped.yaml")
	testutil.FailErr(t, "write outside file", os.WriteFile(outsideTarget, []byte("x: 1\n"), 0o644))
	symlinkPath := filepath.Join(symlinkDir, settingsoverlay.FormatFileName)
	testutil.FailErr(t, "symlink format file", os.Symlink(outsideTarget, symlinkPath))

	deniedCases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"jq_edit mixed dest", toolcontract.ToolJqEdit, map[string]any{"path": relIgnores, "dest": "src/main.go"}},
		{"code_rewrite mixed targets", toolcontract.ToolCodeRewrite, map[string]any{"paths": []any{relIgnores, "src/main.go"}}},
		{"code_rewrite empty paths", toolcontract.ToolCodeRewrite, map[string]any{"paths": []any{}}},
		{"ungated overlay file", toolcontract.ToolEdit, map[string]any{"path": settingsoverlay.Rel(settingsoverlay.BasenameLimits)}},
		{"outside root overlay file", toolcontract.ToolWrite, map[string]any{"path": settingsoverlay.ProjectOverlayPath(outside, settingsoverlay.BasenameIgnores)}},
		{"nested overlay file", toolcontract.ToolWrite, map[string]any{"path": "vendor/" + relIgnores}},
		{"symlinked overlay file", toolcontract.ToolEdit, map[string]any{"path": relFormat}},
		{"unregistered tool", "unregistered_mutator", map[string]any{"path": relIgnores}},
	}
	for _, tc := range deniedCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := eng.EvaluateInvoke(t.Context(), sess, tc.tool, tc.args); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
				t.Fatalf("%s: got %v, want ErrFormatInvalid", tc.name, err)
			}
		})
	}

	// Property: bundled content-mutating tools without declared path_arguments
	// cannot bypass format-invalid gating.
	for name := range schemas.Tools {
		if !toolcontract.MutatesContent(name) {
			continue
		}
		if len(meta.PathArguments(t.Context(), sess.ID, name)) != 0 {
			continue
		}
		if err := eng.EvaluateInvoke(t.Context(), sess, name, map[string]any{"path": relIgnores}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
			t.Fatalf("mutating tool %s without declared path_arguments bypassed gating: %v", name, err)
		}
	}

	// Missing or failing authority must fail closed.
	missingRoot := filepath.Join(t.TempDir(), "does-not-exist")
	authorityCases := []struct {
		name string
		ws   Workspace
		meta *toolexecution.Metadata
	}{
		{
			name: "workspace lacks Roots authority",
			ws:   overlayAuthoritylessWorkspace{settingsRoots: []string{secondary}},
			meta: meta,
		},
		{
			name: "workspace Roots returns error",
			ws:   overlayWiringWorkspace{rootsErr: errors.New("roots unavailable"), settingsRoots: []string{secondary}},
			meta: meta,
		},
		{
			name: "workspace Roots returns empty",
			ws:   overlayWiringWorkspace{settingsRoots: []string{secondary}},
			meta: meta,
		},
		{
			name: "missing overlay root directory",
			ws: overlayWiringWorkspace{
				roots:         []projectroot.RootRef{{ID: "r-missing", Path: missingRoot, IsPrimary: true}},
				settingsRoots: []string{missingRoot},
			},
			meta: meta,
		},
		{
			name: "nil session schema source",
			ws:   ws,
			meta: func() *toolexecution.Metadata {
				m, _ := newRealOverlayMetadata(t)
				m.SetToolSchemas(nil)
				m.SetToolSchemaSource(func(context.Context, string) *toolschema.Config { return nil })
				return m
			}(),
		},
	}
	for _, tc := range authorityCases {
		t.Run(tc.name, func(t *testing.T) {
			policy := newOverlayPolicyService(tc.ws, tc.meta).Policy()
			if err := policy.EvaluateInvoke(t.Context(), sess, toolcontract.ToolEdit, map[string]any{"path": relIgnores}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
				t.Fatalf("%s: got %v, want ErrFormatInvalid", tc.name, err)
			}
		})
	}
}
