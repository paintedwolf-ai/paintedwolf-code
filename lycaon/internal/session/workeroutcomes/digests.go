package workeroutcomes

import (
	"strings"

	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/pkg/api"
)

type Digests struct {
	pending   scopedstore.LRU[string]
	summaries scopedstore.LRU[api.ChangedPathSummary]
}

func NewDigests() *Digests { return &Digests{} }
func (m *Digests) Put(jobID, digest string) {
	if m != nil {
		m.pending.Store(jobID, digest)
	}
}
func (m *Digests) PutChangedSummary(jobID string, summary api.ChangedPathSummary) {
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" || summary.Empty() {
		return
	}
	m.summaries.Store(jobID, *summary.Clone())
}
func (m *Digests) ChangedSummary(jobID string) (*api.ChangedPathSummary, bool) {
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
func (m *Digests) Take(jobID string) string {
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" {
		return ""
	}
	digest, _ := m.pending.LoadAndDelete(jobID)
	return strings.TrimSpace(digest)
}
func (m *Digests) Forget(jobID string) {
	if m != nil {
		jobID = strings.TrimSpace(jobID)
		m.pending.Delete(jobID)
		m.summaries.Delete(jobID)
	}
}

func (m *Digests) ForgetChanged(jobID string) {
	if m != nil {
		m.summaries.Delete(strings.TrimSpace(jobID))
	}
}

func (m *Digests) Digest(jobID string) string {
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" {
		return ""
	}
	digest, _ := m.pending.Load(jobID)
	return strings.TrimSpace(digest)
}
