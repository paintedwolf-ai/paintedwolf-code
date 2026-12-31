package turnguards

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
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

func (w overlayWiringWorkspace) SettingsPath(_ context.Context, _ *api.Session) (string, error) {
	if len(w.settingsRoots) == 0 {
		return "", nil
	}
	return w.settingsRoots[0], nil
}

func (w overlayWiringWorkspace) RootCount(_ context.Context, _ *api.Session) (int, error) {
	return len(w.roots), nil
}

func (w overlayWiringWorkspace) DatabaseFrame(context.Context, *api.Session, string) (*workspace.Frame, error) {
	return nil, nil
}

func (w overlayWiringWorkspace) SettingsRoots(_ context.Context, _ *api.Session) ([]string, error) {
	return append([]string(nil), w.settingsRoots...), nil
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

func (w overlayAuthoritylessWorkspace) SettingsPath(context.Context, *api.Session) (string, error) {
	if len(w.settingsRoots) == 0 {
		return "", nil
	}
	return w.settingsRoots[0], nil
}

func (w overlayAuthoritylessWorkspace) RootCount(context.Context, *api.Session) (int, error) {
	return len(w.settingsRoots), nil
}

func (w overlayAuthoritylessWorkspace) DatabaseFrame(context.Context, *api.Session, string) (*workspace.Frame, error) {
	return nil, nil
}

func (w overlayAuthoritylessWorkspace) SettingsRoots(context.Context, *api.Session) ([]string, error) {
	return append([]string(nil), w.settingsRoots...), nil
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

	// Multi-target, ungated, outside, leaf-symlink, and parent-symlink targets must deny,
	// and symlinks must never redefine the allowlist to admit direct writes to their destinations.
	symlinkDir := filepath.Join(primary, ".paintedwolf")
	testutil.FailErr(t, "mkdir overlay dir", os.MkdirAll(symlinkDir, 0o755))
	insideDir := filepath.Join(primary, "src")
	testutil.FailErr(t, "mkdir inside dir", os.MkdirAll(insideDir, 0o755))
	insideTarget := filepath.Join(insideDir, "unrelated.yaml")
	testutil.FailErr(t, "write inside target", os.WriteFile(insideTarget, []byte("x: 1\n"), 0o644))
	outsideTarget := filepath.Join(outside, "escaped.yaml")
	testutil.FailErr(t, "write outside file", os.WriteFile(outsideTarget, []byte("x: 1\n"), 0o644))
	symlinkPath := filepath.Join(symlinkDir, settingsoverlay.FormatFileName)
	testutil.FailErr(t, "symlink format file inside", os.Symlink(insideTarget, symlinkPath))

	parentSymlinkRoot := t.TempDir()
	redirectedDir := filepath.Join(parentSymlinkRoot, "redirected")
	testutil.FailErr(t, "mkdir redirected dir", os.MkdirAll(redirectedDir, 0o755))
	redirectedTarget := filepath.Join(redirectedDir, settingsoverlay.FormatFileName)
	testutil.FailErr(t, "write redirected target", os.WriteFile(redirectedTarget, []byte("overlay_format: 1\n"), 0o644))
	testutil.FailErr(t, "symlink .paintedwolf parent dir", os.Symlink(redirectedDir, filepath.Join(parentSymlinkRoot, ".paintedwolf")))
	parentSymlinkWS := overlayWiringWorkspace{
		roots:         []projectroot.RootRef{{ID: "r-parent-link", Label: "parent-link", Path: parentSymlinkRoot, IsPrimary: true}},
		settingsRoots: []string{parentSymlinkRoot},
	}
	parentSymlinkEng := newOverlayPolicyService(parentSymlinkWS, meta).Policy()
	parentSymlinkSess := &api.Session{ID: "s-parent-link", WorkspacePath: parentSymlinkRoot, WorkspaceRootID: "r-parent-link"}

	deniedCases := []struct {
		name string
		eng  interface {
			EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error
		}
		sess *api.Session
		tool string
		args map[string]any
	}{
		{"jq_edit mixed dest", eng, sess, toolcontract.ToolJqEdit, map[string]any{"path": relIgnores, "dest": "src/main.go"}},
		{"code_rewrite mixed targets", eng, sess, toolcontract.ToolCodeRewrite, map[string]any{"paths": []any{relIgnores, "src/main.go"}}},
		{"code_rewrite empty paths", eng, sess, toolcontract.ToolCodeRewrite, map[string]any{"paths": []any{}}},
		{"ungated overlay file", eng, sess, toolcontract.ToolEdit, map[string]any{"path": settingsoverlay.Rel(settingsoverlay.BasenameLimits)}},
		{"outside root overlay file", eng, sess, toolcontract.ToolWrite, map[string]any{"path": settingsoverlay.ProjectOverlayPath(outside, settingsoverlay.BasenameIgnores)}},
		{"nested overlay file", eng, sess, toolcontract.ToolWrite, map[string]any{"path": "vendor/" + relIgnores}},
		{"leaf symlink overlay file to workspace file", eng, sess, toolcontract.ToolEdit, map[string]any{"path": relFormat}},
		{"direct write to leaf symlink destination", eng, sess, toolcontract.ToolEdit, map[string]any{"path": "src/unrelated.yaml"}},
		{"parent symlink .paintedwolf dir", parentSymlinkEng, parentSymlinkSess, toolcontract.ToolEdit, map[string]any{"path": relFormat}},
		{"direct write to parent symlink destination", parentSymlinkEng, parentSymlinkSess, toolcontract.ToolEdit, map[string]any{"path": "redirected/" + settingsoverlay.FormatFileName}},
		{"unregistered tool", eng, sess, "unregistered_mutator", map[string]any{"path": relIgnores}},
	}
	for _, tc := range deniedCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.eng.EvaluateInvoke(t.Context(), tc.sess, tc.tool, tc.args); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
				t.Fatalf("%s: got %v, want ErrFormatInvalid", tc.name, err)
			}
		})
	}
	// Replace leaf symlink with one escaping outside root and verify denial too.
	testutil.FailErr(t, "remove inside leaf symlink", os.Remove(symlinkPath))
	testutil.FailErr(t, "symlink format file outside", os.Symlink(outsideTarget, symlinkPath))
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolEdit, map[string]any{"path": relFormat}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("leaf symlink escaping outside root: got %v, want ErrFormatInvalid", err)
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
