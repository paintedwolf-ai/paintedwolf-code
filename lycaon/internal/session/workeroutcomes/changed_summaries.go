package workeroutcomes

import (
	"strings"

	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/pkg/api"
)

// ChangedSummaries holds the changed paths of finished jobs until they settle.
type ChangedSummaries struct {
	byJob scopedstore.LRU[api.ChangedPathSummary]
}

func NewChangedSummaries() *ChangedSummaries { return &ChangedSummaries{} }

func (m *ChangedSummaries) Put(jobID string, summary api.ChangedPathSummary) {
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" || summary.Empty() {
		return
	}
	m.byJob.Store(jobID, *summary.Clone())
}

func (m *ChangedSummaries) Summary(jobID string) (*api.ChangedPathSummary, bool) {
	jobID = strings.TrimSpace(jobID)
	if m == nil || jobID == "" {
		return nil, false
	}
	summary, ok := m.byJob.Load(jobID)
	if !ok || summary.Empty() {
		return nil, false
	}
	return summary.Clone(), true
}

// Forget drops the summary once the job settled.
func (m *ChangedSummaries) Forget(jobID string) {
	if m != nil {
		m.byJob.Delete(strings.TrimSpace(jobID))
	}
}
