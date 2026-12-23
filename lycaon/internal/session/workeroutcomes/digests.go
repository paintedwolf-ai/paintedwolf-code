package workeroutcomes

import (
	"strings"

	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
)

type Digests struct {
	pending   scopedstore.LRU[string]
	summaries scopedstore.LRU[workercompletion.ChangedPathSummary]
}

func NewDigests() *Digests { return &Digests{} }
func (m *Digests) Put(jobID, digest string) {
	if m != nil {
		m.pending.Store(jobID, digest)
	}
}
func (m *Digests) PutChangedSummary(jobID string, summary workercompletion.ChangedPathSummary) {
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" || summary.Empty() {
		return
	}
	m.summaries.Store(jobID, *summary.Clone())
}
func (m *Digests) ChangedSummary(jobID string) (*workercompletion.ChangedPathSummary, bool) {
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" {
		return nil, false
	}
	summary, ok := m.summaries.Load(jobID)
	if !ok || summary.Empty() {
		return nil, false
	}
	return summary.Clone(), true
}
func (m *Digests) Digest(jobID string) string {
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" {
		return ""
	}
	digest, _ := m.pending.Load(jobID)
	return strings.TrimSpace(digest)
}

// Forget drops the digest once the coordinator was shown it.
func (m *Digests) Forget(jobID string) {
	if m != nil {
		m.pending.Delete(strings.TrimSpace(jobID))
	}
}

// ForgetChanged drops the changed-path summary once the job settled.
func (m *Digests) ForgetChanged(jobID string) {
	if m != nil {
		m.summaries.Delete(strings.TrimSpace(jobID))
	}
}
