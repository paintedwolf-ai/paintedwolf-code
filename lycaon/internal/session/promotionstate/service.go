// Package promotionstate plans how the open results of a chat land, and keeps the
// one answer to how they merge that every reader takes.
package promotionstate

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

type Service struct {
	planSources PlanSources
	landing     Landing
	republish   func(ctx context.Context, projectID, sessionID string)
	storedPaths scopedstore.LRU[map[storedKey][]overlayplan.Path]

	// life ends with the engine, and looking counts what runs until then.
	life    context.Context
	end     context.CancelFunc
	looking sync.WaitGroup

	mu      sync.Mutex
	answers scopedstore.LRU[answer]
	running map[string][]*look
	// wanted are the chats whose boards wait for an answer, by what was last read
	// of them, and queue their order.
	wanted          map[string]Open
	queue           []string
	working, closed bool
}

func New() *Service {
	m := &Service{running: map[string][]*look{}, wanted: map[string]Open{}}
	m.life, m.end = context.WithCancel(context.Background())
	return m
}
