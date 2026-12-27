package recordaccess

import (
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
)

// Topology derives record authority from the invocation's identity. A
// worker is named by its record id, the id its rows carry. A job id names one
// round and never stands in for it.
func Topology(tc tools.ToolContext) recordrelations.Topology {
	return recordrelations.Topology{
		SessionID:           strings.TrimSpace(tc.Identity.SessionID),
		RootSessionID:       tc.ChatSessionID(),
		LegID:               strings.TrimSpace(tc.Identity.WorkerLegID),
		WorkerID:            strings.TrimSpace(tc.Identity.WorkerRecordID),
		WorkerJobID:         strings.TrimSpace(tc.Identity.WorkerJobID),
		ActiveRunID:         strings.TrimSpace(tc.Host.ActiveRunID),
		SandboxID:           strings.TrimSpace(tc.Host.SandboxID),
		IsWorker:            strings.TrimSpace(tc.Identity.WorkerJobID) != "" || strings.TrimSpace(tc.Identity.ParentSessionID) != "",
		VisibleRoots:        projectroot.AttachedRootIDs(tc.Source.Roots),
		ReviewAssignments:   maps.Clone(tc.Host.ReviewAssignments),
		ChildWorkerSessions: maps.Clone(tc.Host.ChildWorkerSessions),
	}
}
