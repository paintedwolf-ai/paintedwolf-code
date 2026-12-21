package toolpolicy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// A content write to any format-gated overlay file under a bound project root
// is admitted through Engine.EvaluateInvoke; nested, outside, symlinked,
// multi-target partial, recursive, unbound, or unresolvable paths are denied.
func TestOverlayRepairWritesAreTheFormatGatedFiles(t *testing.T) {
	const writer = toolcontract.ToolEdit
	if !toolcontract.MutatesContent(writer) {
		t.Fatalf("%s does not mutate content", writer)
	}
	root := t.TempDir()
	outside := t.TempDir()
	eng := NewEngine(EngineDeps{
		Rules: staticRuleEvaluator{err: settingsoverlay.ErrFormatInvalid},
		OverlayRootPaths: func(context.Context, *api.Session) []string {
			return []string{root}
		},
	})
	sess := &api.Session{ID: "s-repair", WorkspacePath: root}

	for _, name := range settingsoverlay.FormatGatedFiles() {
		rel := settingsoverlay.Rel(name)
		abs := settingsoverlay.ProjectOverlayPath(root, name)
		for _, path := range []string{rel, "./" + rel, abs} {
			if err := eng.EvaluateInvoke(t.Context(), sess, writer, map[string]any{"path": path}); err != nil {
				t.Fatalf("bound overlay write to %s should be admitted as repair: %v", path, err)
			}
		}
		for _, denied := range []string{
			"vendor/" + rel,
			"nested/" + rel,
			"../other/" + rel,
			settingsoverlay.ProjectOverlayPath(outside, name),
			"@scratch/" + rel,
		} {
			if err := eng.EvaluateInvoke(t.Context(), sess, writer, map[string]any{"path": denied}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
				t.Fatalf("unbound/outside path %s must be denied with ErrFormatInvalid, got %v", denied, err)
			}
		}
	}

	if err := eng.EvaluateInvoke(t.Context(), sess, writer, map[string]any{"path": settingsoverlay.Rel(settingsoverlay.BasenameLimits)}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("ungated overlay file must be denied, got %v", err)
	}

	// jq_edit: dest overrides path as the actual write target.
	relFormat := settingsoverlay.Rel(settingsoverlay.FormatFileName)
	relIgnores := settingsoverlay.Rel(settingsoverlay.BasenameIgnores)
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolJqEdit, map[string]any{"path": relFormat}); err != nil {
		t.Fatalf("in-place jq_edit on format file should be admitted: %v", err)
	}
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolJqEdit, map[string]any{"path": "src/template.yaml", "dest": relFormat}); err != nil {
		t.Fatalf("jq_edit writing dest format file should be admitted: %v", err)
	}
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolJqEdit, map[string]any{"path": relFormat, "dest": "src/evil.yaml"}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("jq_edit with non-overlay dest must be denied, got %v", err)
	}

	// code_rewrite: every target must resolve to a gated overlay file; recursive denies.
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolCodeRewrite, map[string]any{"paths": []any{relFormat, relIgnores}}); err != nil {
		t.Fatalf("code_rewrite covering only gated overlay files should be admitted: %v", err)
	}
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolCodeRewrite, map[string]any{"paths": []any{relFormat, "src/main.go"}}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("code_rewrite with any non-overlay target must be denied, got %v", err)
	}
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolCodeRewrite, map[string]any{"path": relFormat, "recursive": true}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("recursive code_rewrite must be denied, got %v", err)
	}
	if err := eng.EvaluateInvoke(t.Context(), sess, "content_apply", map[string]any{"path": relFormat}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("content_apply without bounded direct target must be denied, got %v", err)
	}
}

func TestOverlayRepairRespectsMultiRootAndFailsClosedOnUnresolvedAuthority(t *testing.T) {
	primary := t.TempDir()
	secondary := t.TempDir()
	unlisted := t.TempDir()
	relFormat := settingsoverlay.Rel(settingsoverlay.FormatFileName)

	roots := []projectroot.RootRef{
		{ID: "r-primary", Label: "primary", Path: primary, IsPrimary: true},
		{ID: "r-secondary", Label: "secondary", Path: secondary},
		{ID: "r-unlisted", Label: "unlisted", Path: unlisted},
	}
	eng := NewEngine(EngineDeps{
		Rules: staticRuleEvaluator{err: settingsoverlay.ErrFormatInvalid},
		WorkspaceRoots: func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
			return roots, nil
		},
		OverlayRootPaths: func(context.Context, *api.Session) []string {
			return []string{primary, secondary}
		},
	})
	sess := &api.Session{ID: "s-multi", WorkspaceRootID: "r-primary"}

	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolWrite, map[string]any{"path": "@secondary/" + relFormat}); err != nil {
		t.Fatalf("labeled bound overlay root write should be admitted: %v", err)
	}
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolWrite, map[string]any{"path": "@unlisted/" + relFormat}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("writable root outside OverlayRootPaths must be denied, got %v", err)
	}

	// Missing or failing WorkspaceRoots authority must deny (no fallback).
	errEng := NewEngine(EngineDeps{
		Rules: staticRuleEvaluator{err: settingsoverlay.ErrFormatInvalid},
		WorkspaceRoots: func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
			return nil, errors.New("stale worktree")
		},
		OverlayRootPaths: func(context.Context, *api.Session) []string {
			return []string{primary}
		},
	})
	if err := errEng.EvaluateInvoke(t.Context(), &api.Session{ID: "s-err", WorkspacePath: primary}, toolcontract.ToolWrite, map[string]any{"path": relFormat}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("WorkspaceRoots error must deny, got %v", err)
	}

	// Non-existent overlay root must deny (never fall back to cleaned spelling).
	missingRoot := filepath.Join(t.TempDir(), "does-not-exist")
	missingEng := NewEngine(EngineDeps{
		Rules: staticRuleEvaluator{err: settingsoverlay.ErrFormatInvalid},
		OverlayRootPaths: func(context.Context, *api.Session) []string {
			return []string{missingRoot}
		},
	})
	if err := missingEng.EvaluateInvoke(t.Context(), &api.Session{ID: "s-missing", WorkspacePath: missingRoot}, toolcontract.ToolWrite, map[string]any{"path": relFormat}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("non-existent overlay root must deny, got %v", err)
	}

	// Symlink inside active overlay pointing outside root (or dangling) must deny.
	overlayDir := settingsoverlay.Dir(primary)
	testutil.FailErr(t, "mkdir overlay dir", os.MkdirAll(overlayDir, 0o755))
	outsideFile := filepath.Join(t.TempDir(), "escaped.yaml")
	testutil.FailErr(t, "write outside file", os.WriteFile(outsideFile, []byte("x: 1\n"), 0o644))
	linkPath := settingsoverlay.ProjectOverlayPath(primary, settingsoverlay.FormatFileName)
	testutil.FailErr(t, "symlink format file", os.Symlink(outsideFile, linkPath))
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolWrite, map[string]any{"path": relFormat}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("symlinked overlay file pointing outside root must deny, got %v", err)
	}

	testutil.FailErr(t, "remove escaping symlink", os.Remove(linkPath))
	testutil.FailErr(t, "create dangling symlink", os.Symlink(filepath.Join(t.TempDir(), "missing.yaml"), linkPath))
	if err := eng.EvaluateInvoke(t.Context(), sess, toolcontract.ToolWrite, map[string]any{"path": relFormat}); !errors.Is(err, settingsoverlay.ErrFormatInvalid) {
		t.Fatalf("dangling symlink overlay file must deny, got %v", err)
	}
}
