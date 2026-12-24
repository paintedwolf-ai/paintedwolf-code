package workeroutcomes

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/findings"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

// Refusals bounds of one worker request.
const (
	maxPeerRefusals     = 8
	maxPeerRefusalBytes = 4096
)

// Findings reads what the workers of a chat shared.
type Findings interface {
	Addressed(ctx context.Context, readerSession string) (findings.Addressed, error)
	Digest(ctx context.Context, rootSession string) (api.FindingsDigest, error)
}

// PeerRefusals supplies refusals that other workers of a chat met.
type PeerRefusals interface {
	RecentForRoot(rootSessionID string, max int) []inject.PeerRefusal
}

// Notes tells a worker, and a person, what the workers of a chat share.
type Notes struct {
	sessions sessiontree.Reader
	findings Findings
	refusals PeerRefusals
}

// NewNotes reads session lineage from sessions. Findings and refusals are set
// once their owners exist.
func NewNotes(sessions sessiontree.Reader) *Notes { return &Notes{sessions: sessions} }

// SetFindings sets the findings the chat's workers shared.
func (m *Notes) SetFindings(findings Findings) { m.findings = findings }

// SetPeers sets the refusals other workers met.
func (m *Notes) SetPeers(refusals PeerRefusals) { m.refusals = refusals }

// FindingCounts counts the findings addressed to a worker's session.
func (m *Notes) FindingCounts(ctx context.Context, childSessionID string) (inject.FindingCounts, error) {
	if m.findings == nil {
		return inject.FindingCounts{}, nil
	}
	counts, err := m.findings.Addressed(ctx, childSessionID)
	return inject.FindingCounts(counts), err
}

// PeerRefusals lists the newest refusals that a chat's workers met, within the
// bounds of one request.
func (m *Notes) PeerRefusals(ctx context.Context, childSessionID string) []inject.PeerRefusal {
	if m.refusals == nil {
		return nil
	}
	used := 0
	recent := m.refusals.RecentForRoot(sessiontree.RootID(ctx, m.sessions, childSessionID), maxPeerRefusals)
	for i, refusal := range recent {
		used += len(refusal.Summary) + len(refusal.Ref) + len(refusal.Agent) + 128
		if used > maxPeerRefusalBytes {
			return recent[:i]
		}
	}
	return recent
}

// FindingsDigest is the chat's newest findings as a person sees them.
func (m *Notes) FindingsDigest(ctx context.Context, rootSessionID string) (api.FindingsDigest, error) {
	if m.findings == nil {
		return api.FindingsDigest{Findings: []api.Finding{}}, nil
	}
	return m.findings.Digest(ctx, rootSessionID)
}
