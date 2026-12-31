package worker

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// JobNamer names the worker and result a job belongs to.
type JobNamer interface {
	NamesByJob(ctx context.Context, jobID string) (workerrecords.JobNames, bool, error)
}

// withResultRef replaces the refusal's job with its worker and result handle,
// the names a coordinator addresses them by.
func withResultRef(ctx context.Context, refs JobNamer, data map[string]any) map[string]any {
	if data == nil {
		return nil
	}
	jobID, _ := data["job_id"].(string)
	delete(data, "job_id")
	if refs == nil || strings.TrimSpace(jobID) == "" {
		return data
	}
	ref, ok, err := refs.NamesByJob(ctx, jobID)
	if err != nil {
		slog.WarnContext(ctx, "name the worker of a refused job", "job_id", jobID, "error", err)
		return data
	}
	if !ok {
		return data
	}
	data["worker"] = ref.Worker
	if ref.Handle != "" {
		data["overlay_id"] = ref.Handle
	}
	return data
}

// overlayHandles maps jobs to their result handles; a job without a settled
// worker result has none and is left out.
func overlayHandles(ctx context.Context, refs JobNamer, jobIDs []string) []string {
	if refs == nil {
		return nil
	}
	var out []string
	for _, id := range jobIDs {
		names, ok, err := refs.NamesByJob(ctx, id)
		if err != nil {
			slog.WarnContext(ctx, "name an overlapping job", "job_id", id, "error", err)
			continue
		}
		if ok && names.Handle != "" {
			out = append(out, names.Handle)
		}
	}
	return out
}

// A job may appear on many paths and in several lists. Resolve its handle
// once so every projection reports the same missing evidence.
type resultHandles map[string]string

func (h resultHandles) named(ids []string) []string {
	var results []string
	for _, id := range ids {
		if handle := h[id]; handle != "" {
			results = append(results, handle)
		}
	}
	return results
}

func resolveOverlayOverlapHandles(ctx context.Context, namer JobNamer, out *api.WorkerMergeResult) resultHandles {
	if namer == nil {
		if len(out.UnreadSiblingJobIDs) > 0 && out.SiblingsUnread == nil {
			unread := idset.UnionSorted(nil, out.UnreadSiblingJobIDs)
			out.SiblingsUnread = &api.WorkerSiblingsUnread{Omitted: len(unread)}
		}
		return nil
	}
	var children []string
	for _, child := range out.Rebased {
		children = append(children, child.OverlayID)
	}
	ids := idset.UnionSorted(out.OverlapJobIDs, out.UnreadSiblingJobIDs, children)
	handles := make(resultHandles, len(ids))
	for _, id := range ids {
		names, ok, err := namer.NamesByJob(ctx, id)
		if err == nil && ok {
			handles[id] = names.Handle
		}
		if handles[id] == "" {
			out.UnreadSiblingJobIDs = append(out.UnreadSiblingJobIDs, id)
		}
	}
	if len(out.UnreadSiblingJobIDs) > 0 && out.SiblingsUnread == nil {
		unread := idset.UnionSorted(nil, out.UnreadSiblingJobIDs)
		results := handles.named(unread)
		out.SiblingsUnread = &api.WorkerSiblingsUnread{Results: results, Omitted: len(unread) - len(results)}
	}
	return handles
}

func (s *MergeService) nameOverlaps(ctx context.Context, out *api.WorkerMergeResult) {
	if s == nil || out == nil {
		return
	}
	resolveOverlayOverlapHandles(ctx, s.Names, out).nameOverlaps(out)
}

func (handles resultHandles) nameOverlaps(out *api.WorkerMergeResult) {
	if handles == nil {
		return
	}
	out.OverlapOverlayIDs = handles.named(out.OverlapJobIDs)
	out.PromoteAfter = handles.named(out.PromoteAfter)
	out.BlockedBy = handles.named(out.BlockedBy)
	out.PathStatus = slices.Clone(out.PathStatus)
	for i := range out.PathStatus {
		row := &out.PathStatus[i]
		row.PromoteAfter = handles.named(row.PromoteAfter)
		row.BlockedBy = handles.named(row.BlockedBy)
	}
	for i := range out.Conflicts {
		out.Conflicts[i].OverlapWorkerIDs = handles.named(out.Conflicts[i].OverlapWorkerIDs)
	}
	var rebased []api.OverlayRebaseOutcome
	for _, child := range out.Rebased {
		if handle := handles[child.OverlayID]; handle != "" {
			child.OverlayID = handle
			rebased = append(rebased, child)
		}
	}
	out.Rebased = rebased
}
