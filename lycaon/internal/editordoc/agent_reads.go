package editordoc

import (
	"context"
	"errors"
	"sync"
)

var ErrAgentReadRequired = errors.New("the agent must read the shared document before editing it")

const maxAgentReadBases = 4096

// ReadBasisLookup answers the revision a response may edit a document from.
// A response freezes its bases before its tools run; nil means no freeze.
type ReadBasisLookup func(documentID string) (revision int64, ok bool)

type agentReadKey struct{ project, session, document string }

// agentReadBasis holds the revision the chat has read whole, zero for none,
// and the parts delivered so far of one it has not.
type agentReadBasis struct {
	revision int64
	used     uint64
	pending  agentReadByteCoverage
}
type agentReadCache struct {
	mu    sync.Mutex
	clock uint64
	bases map[agentReadKey]agentReadBasis
}

// Read leases expire on restart or eviction; editing then requires a fresh read.
func (a *AgentService) RememberAgentRead(projectID, sessionID, documentID string, revision int64) {
	if sessionID == "" || revision <= 0 {
		return
	}
	c := &a.agentReads
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureMapLocked()
	key := agentReadKey{projectID, sessionID, documentID}
	if previous, ok := c.bases[key]; ok && previous.revision > revision {
		return
	}
	c.evictIfNeededLocked(key)
	c.clock++
	c.bases[key] = agentReadBasis{revision: revision, used: c.clock}
}

func (c *agentReadCache) ensureMapLocked() {
	if c.bases == nil {
		c.bases = make(map[agentReadKey]agentReadBasis)
	}
}

func (c *agentReadCache) evictIfNeededLocked(key agentReadKey) {
	if _, exists := c.bases[key]; !exists && len(c.bases) >= maxAgentReadBases {
		var oldest agentReadKey
		used := ^uint64(0)
		for candidate, basis := range c.bases {
			if basis.used < used {
				oldest, used = candidate, basis.used
			}
		}
		delete(c.bases, oldest)
	}
}

func (c *agentReadCache) replaceRevision(projectID, documentID string, fromRevision, toRevision int64) {
	if fromRevision <= 0 || toRevision <= 0 || fromRevision == toRevision {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, basis := range c.bases {
		if key.project != projectID || key.document != documentID {
			continue
		}
		if basis.revision == fromRevision {
			basis.revision = toRevision
		}
		if basis.pending.revision <= fromRevision {
			basis.pending = agentReadByteCoverage{}
		}
		c.bases[key] = basis
	}
}

// DropAgentRead withdraws a chat's basis for a document; the next write needs a read.
func (a *AgentService) DropAgentRead(projectID, sessionID, documentID string) {
	a.agentReads.mu.Lock()
	defer a.agentReads.mu.Unlock()
	delete(a.agentReads.bases, agentReadKey{projectID, sessionID, documentID})
}

func (a *AgentService) AgentReadBase(ctx context.Context, projectID, sessionID, documentID string, frozen ReadBasisLookup) (*Document, error) {
	s := a.s
	c := &s.agentReads
	c.mu.Lock()
	key := agentReadKey{projectID, sessionID, documentID}
	basis, ok := c.bases[key]
	if frozen != nil {
		basis = agentReadBasis{}
		basis.revision, ok = frozen(documentID)
	}
	if ok && frozen == nil {
		c.clock++
		basis.used = c.clock
		c.bases[key] = basis
	}
	c.mu.Unlock()
	if !ok || basis.revision <= 0 {
		return nil, ErrAgentReadRequired
	}
	d, err := s.Pin(ctx, projectID, documentID, basis.revision)
	if errors.Is(err, ErrRevisionConflict) || errors.Is(err, ErrNotFound) {
		s.agentReads.mu.Lock()
		if s.agentReads.bases[key].revision == basis.revision {
			delete(s.agentReads.bases, key)
		}
		s.agentReads.mu.Unlock()
		return nil, ErrAgentReadRequired
	}
	return d, err
}

// FreezeAgentReads binds a model response to reads completed before its tools
// execute; a read in that response cannot advance its own bases.
func (a *AgentService) FreezeAgentReads(projectID, sessionID string) map[string]int64 {
	c := &a.agentReads
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64)
	for key, basis := range c.bases {
		if key.project == projectID && key.session == sessionID && basis.revision > 0 {
			out[key.document] = basis.revision
		}
	}
	return out
}
