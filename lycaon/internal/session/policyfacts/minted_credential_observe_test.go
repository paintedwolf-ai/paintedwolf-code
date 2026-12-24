package policyfacts

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingMintSource struct {
	calls   atomic.Int32
	project atomic.Value
}

func (s *countingMintSource) MintedCredentialRule(action hitl.ProposedAction) (hitl.DetectionMatch, bool) {
	s.calls.Add(1)
	s.project.Store(action.Scope.ProjectID)
	return hitl.DetectionMatch{}, false
}

func TestMintedCredentialObservationTracksReloads(t *testing.T) {
	t.Parallel()
	manager := New(nil)
	manager.SetSources(nil, nil, mintWorkspace{}, nil, nil)
	var published atomic.Pointer[countingMintSource]
	manager.SetMintedCredentialSource(func(projectID string) MintedCredentialSource {
		if projectID != "project" {
			t.Errorf("rules were read for project %q", projectID)
		}
		if source := published.Load(); source != nil {
			return source
		}
		return nil
	})
	manager.SetRememberSecrets(func(string, []secretmatch.Remembered) { t.Error("unmatched output was remembered") })
	session := &api.Session{ID: "session", ProjectID: "project"}
	observe := func() { manager.ObserveMintedCredential(t.Context(), session, "command", nil, "output") }
	first, second := &countingMintSource{}, &countingMintSource{}
	published.Store(first)
	observe()
	published.Store(nil)
	observe()
	published.Store(second)
	observe()
	if first.calls.Load() != 1 || second.calls.Load() != 1 {
		t.Fatalf("detector calls = %d, %d; want one per installed source", first.calls.Load(), second.calls.Load())
	}
	if first.project.Load() != "project" {
		t.Errorf("the judged action names project %v", first.project.Load())
	}
	var workers sync.WaitGroup
	workers.Go(func() {
		for range 100 {
			published.Store(nil)
			published.Store(first)
			published.Store(second)
		}
	})
	for range 3 {
		workers.Go(func() {
			for range 100 {
				observe()
			}
		})
	}
	workers.Wait()
	published.Store(nil)
	calls := first.calls.Load() + second.calls.Load()
	observe()
	if first.calls.Load()+second.calls.Load() != calls {
		t.Fatal("removed detector received an observation")
	}
}

type mintWorkspace struct{}

func (mintWorkspace) SettingsPath(context.Context, *api.Session) string { return "" }
func (mintWorkspace) Roots(context.Context, *api.Session) ([]projectroot.RootRef, error) {
	return nil, nil
}
