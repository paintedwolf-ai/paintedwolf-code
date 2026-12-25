package security

import (
	"context"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/workscope"
)

// transcriptSweeps holds the running transcript sweeps, by session tree.
type transcriptSweeps struct {
	group workscope.Group
	mu    sync.Mutex
	trees map[string]*treeSweeps
}

// treeSweeps is one tree's sweeps. They share a fate, because the running one also covers
// evidence that arrives while it runs.
type treeSweeps struct {
	next    int
	cancels map[int]context.CancelFunc
	// learned marks evidence that a restart forgets.
	learned bool
}

func (s *transcriptSweeps) begin(parent context.Context, growth secretharvest.Growth) (context.Context, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	admitted, done, err := s.group.Begin(parent)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(admitted)
	tree := s.trees[growth.RootSessionID]
	if tree == nil {
		tree = &treeSweeps{cancels: map[int]context.CancelFunc{}}
		if s.trees == nil {
			s.trees = map[string]*treeSweeps{}
		}
		s.trees[growth.RootSessionID] = tree
	}
	tree.learned = tree.learned || !growth.Durable
	id := tree.next
	tree.next++
	tree.cancels[id] = cancel
	return ctx, func() {
		s.mu.Lock()
		delete(tree.cancels, id)
		if len(tree.cancels) == 0 {
			delete(s.trees, growth.RootSessionID)
		}
		s.mu.Unlock()
		cancel()
		done()
	}, nil
}

// close cancels the sweeps the next start repeats. A sweep for a learned value may run until ctx
// ends and is then cancelled too. A cancelled sweep stops at its next row, so joining it is short.
func (s *transcriptSweeps) close(ctx context.Context) {
	s.mu.Lock()
	s.group.Seal()
	for _, tree := range s.trees {
		if tree.learned {
			continue
		}
		for _, cancel := range tree.cancels {
			cancel()
		}
	}
	s.mu.Unlock()
	if s.group.Wait(ctx) == nil {
		return
	}
	s.group.Stop()
	_ = s.group.Wait(context.WithoutCancel(ctx))
	slog.WarnContext(ctx, "transcript sweeps were cancelled at shutdown; stored rows may keep secrets learned in this run")
}
