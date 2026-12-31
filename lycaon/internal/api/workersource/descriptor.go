package workersource

import (
	"github.com/lycaon/lycaon/internal/workerworkspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Descriptor projects the workspace identity and any available change summary.
func Descriptor(d workerworkspace.Descriptor, marks *workerworkspace.ChangeMarks) wire.WorkerWorkspaceDescriptor {
	roots := make([]wire.WorkerWorkspaceRoot, 0, len(d.Roots))
	for _, r := range d.Roots {
		roots = append(roots, wire.WorkerWorkspaceRoot{
			CapturedRootID: r.CapturedRootID,
			Label:          r.Label,
			IsPrimary:      r.IsPrimary,
			DisplayPrefix:  r.DisplayPrefix,
		})
	}
	dto := wire.WorkerWorkspaceDescriptor{
		WorkspaceKey:   d.WorkspaceKey,
		WorkerRecordID: d.WorkerRecordID,
		BindingJobID:   d.BindingJobID,
		Preparation:    d.Preparation,
		Label:          d.Label(),
		WorkerName:     d.WorkerName,
		AgentType:      d.AgentType,
		Brief:          d.Brief,
		State:          wire.WorkerWorkspaceState(d.State),
		Incarnation:    d.Incarnation,
		Roots:          roots,
	}
	if marks != nil && marks.Ready {
		if marks.Unavailable {
			dto.ChangesUnavailable = true
		} else {
			dto.ChangeSummary = &wire.WorkerWorkspaceChangeSummary{
				Changed:         marks.Summary.Changed,
				Deleted:         marks.Summary.Deleted,
				UnmappedChanges: marks.Summary.UnmappedChanges,
			}
		}
	}
	return dto
}
