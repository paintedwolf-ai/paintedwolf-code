package catalog

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/noticeerr"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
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
		t.Fatalf("directory = %q, %v", got, err)
	}
	if fallbackCalls != 0 {
		t.Fatalf("fallback calls = %d", fallbackCalls)
	}
}

func TestProjectDirectoryFallbackHandlesUnavailableSession(t *testing.T) {
	for _, lookup := range []sessionLookup{
		func(context.Context, string) (*api.Session, error) { return nil, errors.New("session unavailable") },
		func(context.Context, string) (*api.Session, error) { return &api.Session{}, nil },
	} {
		resolver := Resolver{Sessions: lookup, ProjectDirFallback: func(_ context.Context, id string) (string, error) {
			if id != "session-1" {
				t.Fatalf("fallback session = %q", id)
			}
			return " /fallback ", nil
		}}
		if got, err := resolver.ProjectDir(t.Context(), " session-1 "); err != nil || got != "/fallback" {
			t.Fatalf("directory = %q, %v", got, err)
		}
		resolver.ProjectDirFallback = func(context.Context, string) (string, error) { return "/unusable", errors.New("failed") }
		var unread *noticeerr.UnreadError
		if got, err := resolver.ProjectDir(t.Context(), "session-1"); got != "" || !errors.As(err, &unread) {
			t.Fatalf("failed fallback directory = %q, %v", got, err)
		}
		if _, err := resolver.ForRun(t.Context(), &api.WorkflowRun{SessionID: "session-1", WorkflowID: "plan"}); runstate.EndsRun(err) || !errors.As(err, &unread) {
			t.Fatalf("workflow of a run whose folder cannot be read = %v", err)
		}
	}
}

func TestEmptyRunHasNoSessionLookup(t *testing.T) {
	resolver := Resolver{Sessions: sessionLookup(func(context.Context, string) (*api.Session, error) {
		t.Fatal("unexpected session lookup")
		return nil, nil
	})}
	if got, err := resolver.ProjectDirForRun(t.Context(), nil); err != nil || got != "" {
		t.Fatalf("nil run directory = %q, %v", got, err)
	}
	if got, err := resolver.ProjectDir(t.Context(), " "); err != nil || got != "" {
		t.Fatalf("empty session directory = %q, %v", got, err)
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
		t.Fatal("host overlay must not become session scope")
	}
}

type storedRun struct {
	manifest string
	err      error
}

func (r storedRun) RunManifest(context.Context, string) (string, error) { return r.manifest, r.err }
func (r storedRun) Get(context.Context, string) (*api.WorkflowRun, error) {
	return nil, errors.New("unexpected run lookup")
}

// A stored workflow that cannot be used makes the run unavailable; one that
// could not be read says nothing about it.
func TestStoredWorkflowIsUnavailableOnlyWhenItWasRead(t *testing.T) {
	other, err := workflowdef.EncodeRunManifest(workflowdef.Manifest{ID: "other", Version: "1.0.0"})
	if err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	unread := errors.New("store cannot be read")
	run := &api.WorkflowRun{ID: "run-1", SessionID: "session-1", WorkflowID: "plan", WorkflowVersion: "1.0.0"}
	for name, tc := range map[string]struct {
		stored      storedRun
		unavailable bool
	}{
		"undecodable":      {storedRun{manifest: "{"}, true},
		"another workflow": {storedRun{manifest: other}, true},
		"unread":           {storedRun{err: unread}, false},
	} {
		_, err := Resolver{Runs: tc.stored}.ForRun(t.Context(), run)
		var unavailable *runstate.WorkflowVersionUnavailableError
		if errors.As(err, &unavailable) != tc.unavailable || errors.Is(err, unread) == tc.unavailable {
			t.Errorf("%s stored workflow = %v", name, err)
		}
	}
}
