package eventing

import (
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/agentpresence"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

const presenceChatCacheSize = 1024

type presenceSessions interface {
	Get(context.Context, string) (*api.Session, error)
}

// Cache durable chat placement only. A child session can serve multiple jobs.
type presenceChats struct {
	store      presenceSessions
	workerJobs func(ctx context.Context, childSessionID string) (*api.WorkerTask, bool, error)

	mu    sync.Mutex
	cache map[string]agentpresence.ChatRef
}

func (c *presenceChats) Chat(ctx context.Context, sessionID string) (agentpresence.ChatRef, bool) {
	sessionID = strings.TrimSpace(sessionID)
	c.mu.Lock()
	ref, ok := c.cache[sessionID]
	c.mu.Unlock()
	if !ok {
		if c.store == nil {
			return agentpresence.ChatRef{}, false
		}
		sess, err := c.store.Get(ctx, sessionID)
		if err != nil || sess == nil || strings.TrimSpace(sess.ProjectID) == "" {
			return agentpresence.ChatRef{}, false
		}
		ref = agentpresence.ChatRef{ProjectID: sess.ProjectID, SessionID: sess.ID, Title: sess.Title}
		if sess.IsWorkerChild() {
			chat, err := c.store.Get(ctx, sessiontree.Root(sess))
			if err != nil || chat == nil {
				return agentpresence.ChatRef{}, false
			}
			ref.SessionID, ref.Title = chat.ID, chat.Title
		}
		c.mu.Lock()
		if c.cache == nil || len(c.cache) >= presenceChatCacheSize {
			c.cache = make(map[string]agentpresence.ChatRef)
		}
		cached := ref
		cached.Title = ""
		c.cache[sessionID] = cached
		c.mu.Unlock()
	}
	if ref.SessionID != sessionID {
		if c.workerJobs == nil {
			return agentpresence.ChatRef{}, false
		}
		task, found, err := c.workerJobs(ctx, sessionID)
		if err != nil || !found || task == nil || task.ID == "" {
			return agentpresence.ChatRef{}, false
		}
		ref.JobID = task.ID
	}
	return ref, true
}
