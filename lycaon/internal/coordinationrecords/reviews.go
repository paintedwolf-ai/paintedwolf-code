package coordinationrecords

import (
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

func (d Deps) readReviewRuns(ctx context.Context, req recordrelations.Request) ([]recordrelations.ReviewRunsRow, error) {
	if d.IsWorker {
		// Workers read only their own assigned subject, never run summaries.
		return nil, nil
	}
	runs, err := d.Reviews.Runs(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, err
	}
	filterRun, _ := req.Equal["run_id"].(string)
	out := make([]recordrelations.ReviewRunsRow, 0, len(runs))
	for _, r := range runs {
		if filterRun != "" && r.RunID != filterRun {
			continue
		}
		out = append(out, recordrelations.ReviewRunsRow{
			RunId:              r.RunID,
			Phase:              r.Phase,
			Revision:           strPtr(r.Revision),
			WorkIds:            jsonPtr(r.WorkIDs),
			Questions:          jsonPtr(r.Questions),
			ReviewPrerequisite: jsonPtr(r.ReviewPrerequisite),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RunId < out[j].RunId })
	return out, nil
}

func (d Deps) readReviewAssignments(ctx context.Context, req recordrelations.Request) ([]recordrelations.ReviewAssignmentsRow, error) {
	if d.IsWorker {
		return nil, nil
	}
	items, err := d.Reviews.Assignments(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, err
	}
	filterAssign, _ := req.Equal["assignment_id"].(string)
	filterRun, _ := req.Equal["run_id"].(string)
	out := make([]recordrelations.ReviewAssignmentsRow, 0, len(items))
	for _, a := range items {
		if filterAssign != "" && a.AssignmentID != filterAssign {
			continue
		}
		if filterRun != "" && a.RunID != filterRun {
			continue
		}
		out = append(out, recordrelations.ReviewAssignmentsRow{
			AssignmentId:      a.AssignmentID,
			RunId:             a.RunID,
			WorkId:            strPtr(a.WorkID),
			Agent:             strPtr(a.Agent),
			Purpose:           strPtr(a.Purpose),
			JobStatus:         strPtr(a.JobStatus),
			Revision:          strPtr(a.Revision),
			PredecessorJobIds: jsonPtr(a.PredecessorJobIDs),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AssignmentId < out[j].AssignmentId })
	return out, nil
}

func (d Deps) readReviewSubjects(ctx context.Context, req recordrelations.Request) ([]recordrelations.ReviewSubjectsRow, error) {
	items, err := d.Reviews.Subjects(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, err
	}
	filterAssign, _ := req.Equal["assignment_id"].(string)
	out := make([]recordrelations.ReviewSubjectsRow, 0, len(items))
	for _, s := range items {
		if filterAssign != "" && s.AssignmentID != filterAssign {
			continue
		}
		if d.IsWorker && (d.ReviewAssignments == nil || !d.ReviewAssignments[s.AssignmentID]) {
			continue
		}
		subjectText := d.redactUnreadableSubjectPaths(s.Subject, s.ReferencedPaths)
		out = append(out, recordrelations.ReviewSubjectsRow{
			AssignmentId:     s.AssignmentID,
			Purpose:          strPtr(s.Purpose),
			CoverageRequired: boolInt64Ptr(s.CoverageRequired),
			Revision:         strPtr(s.Revision),
			Facts:            jsonPtr(s.Facts),
			Candidate:        jsonPtr(s.Candidate),
			Subject:          subjectText,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AssignmentId < out[j].AssignmentId })
	return out, nil
}

// redactUnreadableSubjectPaths removes referenced source paths whose root the
// reader cannot read: a visible parent review never exposes a path in a
// withheld root.
func (d Deps) redactUnreadableSubjectPaths(subject string, refs []RootedPath) string {
	if d.VisibleRoots == nil || len(refs) == 0 {
		return subject
	}
	out := subject
	for _, ref := range refs {
		if ref.RootID == "" || d.VisibleRoots[ref.RootID] {
			continue
		}
		if p := strings.TrimSpace(ref.Path); p != "" {
			out = strings.ReplaceAll(out, p, "")
		}
	}
	return out
}
