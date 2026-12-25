package policyindex

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/pkg/api"
)

// indexed schedules a build the way Index does and returns what it published.
func indexed(m *Service, sessionID, workspacePath string) *governance.AgentsMDSessionState {
	m.scheduleWarm(context.Background(), sessionID, workspacePath)
	m.bgWG.Wait()
	state, _ := m.publishedState(sessionID, workspacePath)
	return state
}

func warmIndex(m *Service, sess *api.Session) {
	workspacePath, err := m.sessionPath(context.Background(), sess)
	if err == nil {
		indexed(m, sess.ID, workspacePath)
	}
}

// Requests that arrive while a workspace is walked share that walk, and a failed walk is retried.
func TestAgentsMDIndexBuildsOnceForConcurrentRequests(t *testing.T) {
	const sid, workspacePath = "sess-agents-md-race", "/workspace/does-not-matter"
	m := &Service{}
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	m.listIndex = func(context.Context, string) ([]governance.ResolvedAgentsMD, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return nil, errors.New("transient index error")
		}
		return []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}}, nil
	}
	m.scheduleWarm(t.Context(), sid, workspacePath)
	<-entered
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() { m.scheduleWarm(t.Context(), sid, workspacePath) })
	}
	wg.Wait()
	close(release)
	m.bgWG.Wait()
	if _, ok := m.publishedState(sid, workspacePath); ok || calls.Load() != 1 {
		t.Fatalf("failed walk published=%v after %d walks, want one unpublished walk", ok, calls.Load())
	}
	if state := indexed(m, sid, workspacePath); state == nil || len(state.Snapshot()) != 1 || calls.Load() != 2 {
		t.Fatalf("retry state=%+v after %d walks, want one entry from a second walk", state, calls.Load())
	}
}

// Concurrent SetIndex/Snapshot on a shared state are race-free.
func TestAgentsMDSessionStateSnapshotSetConcurrentSafe(t *testing.T) {
	state := &governance.AgentsMDSessionState{RootPath: "/workspace"}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			state.SetIndex([]governance.ResolvedAgentsMD{{Path: "AGENTS.md"}})
			_ = state.Snapshot()
		}(i)
	}
	wg.Wait()
	index := state.Snapshot()
	if len(index) != 1 {
		t.Fatalf("got %d index entries, want 1", len(index))
	}
}

func TestAgentsMDIndexCachesEmptyResultAndRetriesFailure(t *testing.T) {
	m := &Service{}
	calls := 0
	m.listIndex = func(context.Context, string) ([]governance.ResolvedAgentsMD, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("walk unavailable")
		}
		return nil, nil
	}
	first := indexed(m, "session", "/root")
	if first != nil {
		t.Fatal("failed walk became authoritative")
	}
	second := indexed(m, "session", "/root")
	if second == nil {
		t.Fatal("empty index was not retained")
	}
	indexed(m, "session", "/root")
	if calls != 2 {
		t.Fatalf("empty workspace was walked again: %d calls", calls)
	}
	indexed(m, "session", "/different-root")
	if calls != 3 {
		t.Fatal("root change reused another workspace index")
	}
	m.Forget("session")
	indexed(m, "session", "/different-root")
	if calls != 4 {
		t.Fatal("session invalidation retained index")
	}
}
