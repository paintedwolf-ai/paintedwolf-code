package catalog

import (
	"context"
	"errors"
	"testing"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	"github.com/lycaon/lycaon/pkg/api"
)

type sessionLookup func(context.Context, string) (*api.Session, error)

func (f sessionLookup) Get(ctx context.Context, id string) (*api.Session, error) { return f(ctx, id) }

func TestProjectDirectoryUsesSessionBeforeFallback(t *testing.T) {
	fallbackCalls := 0
	resolver := Resolver{
		Sessions: sessionLookup(func(_ context.Context, id string) (*api.Session, error) {
			if id != "session-1" {
				t.Fatalf("session lookup = %q", id)
			}
			return &api.Session{WorkspacePath: " /workspace/project "}, nil
		}),
		ProjectDirFallback: func(context.Context, string) (string, error) { fallbackCalls++; return "/fallback", nil },
	}
	if got, err := resolver.ProjectDirForRun(t.Context(), &api.WorkflowRun{SessionID: " session-1 "}); err != nil || got != "/workspace/project" {
		t.Fatalf("directory = %q, err = %v", got, err)
	}
	if fallbackCalls != 0 {
		t.Fatalf("fallback calls = %d", fallbackCalls)
	}
}

func TestChatWithoutWorkspaceUsesTheFallbackFolder(t *testing.T) {
	resolver := Resolver{
		Sessions: sessionLookup(func(context.Context, string) (*api.Session, error) { return &api.Session{}, nil }),
		ProjectDirFallback: func(_ context.Context, id string) (string, error) {
			if id != "session-1" {
				t.Fatalf("fallback session = %q", id)
			}
			return " /fallback ", nil
		},
	}
	if got, err := resolver.ProjectDir(t.Context(), " session-1 "); err != nil || got != "/fallback" {
		t.Fatalf("directory = %q, err = %v", got, err)
	}
}

type noStoredManifest struct{ RunReader }

func (noStoredManifest) RunManifest(context.Context, string) (string, error) { return "", nil }

func TestFailedProjectReadIsNotAMissingProjectOrWorkflow(t *testing.T) {
	failed := errors.New("read failed")
	chat := func(session *api.Session, err error) sessionLookup {
		return func(context.Context, string) (*api.Session, error) { return session, err }
	}
	for name, resolver := range map[string]Resolver{
		"chat":     {Sessions: chat(nil, failed), ProjectDirFallback: func(context.Context, string) (string, error) { return "/fallback", nil }},
		"fallback": {Sessions: chat(&api.Session{}, nil), ProjectDirFallback: func(context.Context, string) (string, error) { return "/unusable", failed }},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := resolver.ProjectDir(t.Context(), "session-1"); !errors.Is(err, failed) || got != "" {
				t.Fatalf("directory = %q, err = %v", got, err)
			}
			resolver.Runs = noStoredManifest{}
			_, err := resolver.ForRun(t.Context(), &api.WorkflowRun{ID: "run", SessionID: "session-1", WorkflowID: "project-flow", WorkflowVersion: "1.0.0"})
			if !errors.Is(err, failed) {
				t.Fatalf("workflow of the run: %v", err)
			}
		})
	}
}

type failingDrafts struct {
	workflowdrafts.Store
	err error
}

func (s failingDrafts) ListBySession(context.Context, string) ([]workflowdrafts.Record, error) {
	return nil, s.err
}

func TestFailedDraftReadIsNotAnUnscopedWorkflow(t *testing.T) {
	failed := errors.New("read failed")
	resolver := Resolver{SessionStore: failingDrafts{err: failed}}
	if scoped, err := resolver.SessionScoped(t.Context(), "", "session-1", "plan", "1.0.0"); !errors.Is(err, failed) || scoped {
		t.Fatalf("scoped = %v, err = %v", scoped, err)
	}
}

func TestEmptyRunHasNoSessionLookup(t *testing.T) {
	resolver := Resolver{Sessions: sessionLookup(func(context.Context, string) (*api.Session, error) {
		t.Fatal("unexpected session lookup")
		return nil, nil
	})}
	if got, err := resolver.ProjectDirForRun(t.Context(), nil); err != nil || got != "" {
		t.Fatalf("nil run directory = %q, err = %v", got, err)
	}
	if got, err := resolver.ProjectDir(t.Context(), " "); err != nil || got != "" {
		t.Fatalf("empty session directory = %q, err = %v", got, err)
	}
	if _, err := resolver.ForRun(t.Context(), nil); err == nil {
		t.Fatal("nil run must reject manifest resolution")
	}
}

func TestRunManifestUsesOverlayWithoutMutatingRegistry(t *testing.T) {
	overlayManifest := workflowdef.Manifest{ID: "plan", Version: "1.0.0", Name: "host plan"}
	overlay := workflowdef.NewRegistry(map[string]workflowdef.Manifest{workflowdef.ManifestKey("plan", "1.0.0"): overlayManifest})
	resolver := Resolver{Overlay: overlay}
	got, err := resolver.ForRun(t.Context(), &api.WorkflowRun{SessionID: "session-1", WorkflowID: "plan", WorkflowVersion: "1.0.0"})
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if got.Name != "host plan" {
		t.Fatalf("resolved name = %q", got.Name)
	}
	merged, err := resolver.Registry(t.Context(), "", "session-1")
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	if len(merged.All()) <= len(overlay.All()) {
		t.Fatal("overlay replaced bundled catalog instead of merging")
	}
	if len(overlay.All()) != 1 {
		t.Fatal("merge mutated overlay registry")
	}
	if scoped, err := resolver.SessionScoped(t.Context(), "", "session-1", "plan", "1.0.0"); err != nil || scoped {
		t.Fatalf("host overlay must not become session scope: err = %v", err)
	}
}
