package resultrelations

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// maxPreviewed bounds the results of one preview, with those they build on.
const maxPreviewed = 8

// PreviewRefusedError is a preview that was not made.
type PreviewRefusedError struct {
	promotionstate.ComposeRefusedError
	// OverlayID names the result the reason is about, when it is one of the chat.
	OverlayID string
}

func (e *PreviewRefusedError) RejectCode() policycode.Code {
	switch e.Reason {
	case promotionstate.ComposeBaseMissing:
		return policycode.OverlayPreviewBaseMissing
	case promotionstate.ComposeTooMany, promotionstate.ComposeTooLarge:
		return policycode.OverlayPreviewTooLarge
	default:
		return policycode.OverlayPreviewUnavailable
	}
}

func (e *PreviewRefusedError) RejectData() map[string]any {
	data := map[string]any{"reason": string(e.Reason)}
	if e.OverlayID != "" {
		data["overlay_id"] = e.OverlayID
	}
	if e.Limit > 0 {
		data["count"], data["limit"] = e.Count, e.Limit
	}
	if e.MaxBytes > 0 {
		data["total_bytes"], data["max_bytes"] = e.Bytes, e.MaxBytes
	}
	return data
}

func refused(reason promotionstate.ComposeReason, overlayID string) *PreviewRefusedError {
	return &PreviewRefusedError{ComposeRefusedError: promotionstate.ComposeRefusedError{Reason: reason}, OverlayID: overlayID}
}

// resultPreview lands results together in the host's order and lists what each
// changes there. The files are those the project holds when it is asked.
func (r reader) resultPreview(ctx context.Context, req recordrelations.Request) (answer[recordrelations.ResultPreviewRow], error) {
	if r.isWorker {
		return nil, refused(promotionstate.ComposeNotCoordinator, "")
	}
	asked, _ := req.Equal["overlay_ids"].(string)
	handles, err := previewed(asked)
	if err != nil {
		return nil, err
	}
	expand := true
	if value, given := req.Equal["expand_lineage"].(int64); given {
		expand = value != 0
	}
	g, err := r.gather(ctx, req)
	return func(ctx context.Context) ([]recordrelations.ResultPreviewRow, []recordrelations.Incomplete, error) {
		return g.preview(ctx, handles, expand)
	}, err
}

func (g gathered) preview(ctx context.Context, handles []string, expand bool) (out []recordrelations.ResultPreviewRow, gaps []recordrelations.Incomplete, err error) {
	plan, err := g.plan(ctx)
	if err != nil {
		return nil, nil, err
	}
	jobs, err := plan.inOrder(handles, expand)
	if err != nil {
		return nil, nil, err
	}
	composed, err := g.promotion.Compose(ctx, g.open, jobs)
	if why := (*promotionstate.ComposeRefusedError)(nil); errors.As(err, &why) {
		if why.Err != nil {
			slog.WarnContext(ctx, "compose results", "job_id", why.JobID, "error", why.Err)
		}
		return nil, nil, &PreviewRefusedError{ComposeRefusedError: *why, OverlayID: plan.byJob[why.JobID].ResultID}
	}
	if err != nil {
		return nil, nil, err
	}
	for i, result := range composed.Results {
		for _, file := range result.Files {
			var status string
			switch file.Needs {
			case overlayplan.NeedsResolution:
				status = StatusConflict
			case overlayplan.NeedsValidSyntax:
				status = StatusInvalidSyntax
			case overlayplan.NeedsSyntaxCheck:
				status = StatusUnknown
			default:
				status = StatusClean
			}
			out = append(out, recordrelations.ResultPreviewRow{
				PreviewId: composed.ID, Position: int64(i + 1), OverlayId: plan.byJob[result.JobID].ResultID, Lands: flag(result.Lands),
				RootId: file.RootID, Path: file.Rel, ChangeKind: file.Change, Status: status, RowUntrusted: true,
			})
		}
	}
	return out, nil, nil
}

// previewed reads the results a preview is asked for: one handle, or a JSON
// list of them.
func previewed(asked string) ([]string, error) {
	handles := []string{strings.TrimSpace(asked)}
	if strings.HasPrefix(handles[0], "[") {
		handles = nil
		if err := json.Unmarshal([]byte(asked), &handles); err != nil {
			return nil, &recordrelations.FilterRequiredError{Relation: recordrelations.ResultPreview, Column: "overlay_ids"}
		}
	}
	slices.Sort(handles)
	if handles = slices.Compact(handles); len(handles) == 0 || handles[0] == "" {
		return nil, &recordrelations.FilterRequiredError{Relation: recordrelations.ResultPreview, Column: "overlay_ids"}
	}
	return handles, nil
}

// inOrder names the jobs of the asked results as the plan would land them, a
// base before what builds on it. With expand, bases that were not asked for join
// them. A worker's earlier rounds land with the later one and are not inputs.
func (p planned) inOrder(handles []string, expand bool) ([]string, error) {
	jobs := map[string]bool{}
	for _, handle := range handles {
		at := slices.IndexFunc(p.Entries, func(e overlayplan.Entry) bool { return e.Handle == handle })
		if at < 0 {
			return nil, refused(promotionstate.ComposeIneligible, handle)
		}
		jobs[p.Entries[at].JobID] = true
	}
	bases := map[string][]string{}
	for _, handle := range handles {
		at := slices.IndexFunc(p.results, func(res workerrecords.LineageResult) bool { return res.ResultID == handle })
		if at < 0 {
			return nil, refused(promotionstate.ComposeIneligible, handle)
		}
		if err := p.addBases(p.results[at], jobs, bases, expand); err != nil {
			return nil, err
		}
	}
	if len(jobs) > maxPreviewed {
		return nil, &PreviewRefusedError{ComposeRefusedError: promotionstate.ComposeRefusedError{Reason: promotionstate.ComposeTooMany, Count: len(jobs), Limit: maxPreviewed}}
	}
	left := make([]overlayplan.Entry, 0, len(jobs))
	for _, e := range p.Entries {
		if jobs[e.JobID] {
			left = append(left, e)
		}
	}
	last := len(p.Entries) + 1
	slices.SortStableFunc(left, func(a, b overlayplan.Entry) int {
		return cmp.Compare(cmp.Or(a.Position, last), cmp.Or(b.Position, last))
	})
	var order []string
	for len(left) > 0 {
		next := slices.IndexFunc(left, func(e overlayplan.Entry) bool {
			return !slices.ContainsFunc(bases[e.JobID], func(base string) bool { return !slices.Contains(order, base) })
		})
		if next < 0 {
			return nil, refused(promotionstate.ComposeBaseBlocked, left[0].Handle)
		}
		order = append(order, left[next].JobID)
		left = slices.Delete(left, next, next+1)
	}
	return order, nil
}

// addBases records which of the jobs a result builds on.
func (p planned) addBases(result workerrecords.LineageResult, jobs map[string]bool, bases map[string][]string, expand bool) error {
	if _, done := bases[result.JobID]; done {
		return nil
	}
	bases[result.JobID] = nil
	line, err := p.lineage.Of(result.JobID)
	if err != nil {
		return &PreviewRefusedError{ComposeRefusedError: promotionstate.ComposeRefusedError{Reason: promotionstate.ComposeUnreadable, Err: err}, OverlayID: result.ResultID}
	}
	if line.Obstacle != nil {
		return refused(promotionstate.ComposeBaseBlocked, cmp.Or(p.byJob[line.Obstacle.JobID].ResultID, result.ResultID))
	}
	own, _ := p.lineage.Result(result.JobID)
	for _, carried := range line.Unlanded {
		if carried.WorkerID == own.WorkerID && !jobs[carried.JobID] {
			continue
		}
		base := p.byJob[carried.JobID]
		if !jobs[carried.JobID] && !expand {
			return refused(promotionstate.ComposeBaseMissing, base.ResultID)
		}
		jobs[carried.JobID] = true
		bases[result.JobID] = append(bases[result.JobID], carried.JobID)
		if err := p.addBases(base, jobs, bases, expand); err != nil {
			return err
		}
	}
	return nil
}
