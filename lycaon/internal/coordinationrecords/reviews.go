package coordinationrecords

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

func (d Deps) readReviewRuns(ctx context.Context, req recordrelations.Request) ([]recordrelations.ReviewRunsRow, error) {
	if d.ActiveRunErr != nil {
		return nil, d.ActiveRunErr
	}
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
		if d.ActiveRunID != "" && r.RunID != d.ActiveRunID {
			continue
		}
		if filterRun != "" && r.RunID != filterRun {
			continue
		}
		questions := jsonPtr(r.Questions)
		out = append(out, recordrelations.ReviewRunsRow{
			RunId:              r.RunID,
			Phase:              r.Phase,
			Revision:           strPtr(r.Revision),
			WorkIds:            jsonPtr(r.WorkIDs),
			Questions:          questions,
			ReviewPrerequisite: jsonPtr(r.ReviewPrerequisite),
			RowUntrusted:       questions != nil,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RunId < out[j].RunId })
	return out, nil
}

func (d Deps) readReviewAssignments(ctx context.Context, req recordrelations.Request) ([]recordrelations.ReviewAssignmentsRow, error) {
	if d.ActiveRunErr != nil {
		return nil, d.ActiveRunErr
	}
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
		if d.ActiveRunID != "" && a.RunID != d.ActiveRunID {
			continue
		}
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

func (d Deps) readReviewSubjects(ctx context.Context, req recordrelations.Request) ([]recordrelations.ReviewSubjectsRow, []recordrelations.Incomplete, error) {
	if d.ActiveRunErr != nil {
		return nil, nil, d.ActiveRunErr
	}
	if d.IsWorker {
		// Fail closed: worker review projection requires complete worker, job,
		// active-run, and assignment identities; missing any identity never broadens scope.
		if strings.TrimSpace(d.WorkerID) == "" || strings.TrimSpace(d.WorkerJobID) == "" || strings.TrimSpace(d.ActiveRunID) == "" || len(d.ReviewAssignments) == 0 {
			return nil, nil, nil
		}
	}
	items, err := d.Reviews.Subjects(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	filterAssign, _ := req.Equal["assignment_id"].(string)
	out := make([]recordrelations.ReviewSubjectsRow, 0, len(items))
	hidden := false
	for _, s := range items {
		if !d.reviewSubjectPermitted(s) {
			continue
		}
		if filterAssign != "" && s.AssignmentID != filterAssign {
			continue
		}
		authFacts := d.projectAuthorizedFacts(s.Facts)
		authCandidate := d.projectAuthorizedCandidate(s.Candidate)
		hidden = hidden || len(authFacts) < len(s.Facts) || len(authCandidate.Items) < len(s.Candidate.Items)
		out = append(out, recordrelations.ReviewSubjectsRow{
			AssignmentId:     s.AssignmentID,
			Purpose:          strPtr(s.Purpose),
			CoverageRequired: boolInt64Ptr(s.CoverageRequired),
			Revision:         strPtr(s.Revision),
			Facts:            jsonPtr(authFacts),
			Candidate:        jsonPtr(authCandidate),
			Subject:          renderSubject(authFacts, authCandidate),
			RowUntrusted:     true,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AssignmentId < out[j].AssignmentId })
	return out, d.gap(recordrelations.ReasonWithheld, hidden), nil
}

func (d Deps) reviewSubjectPermitted(s ReviewSubjectRecord) bool {
	runID := strings.TrimSpace(s.RunID)
	assignID := strings.TrimSpace(s.AssignmentID)
	if runID == "" || assignID == "" {
		return false
	}
	if !d.IsWorker {
		if active := strings.TrimSpace(d.ActiveRunID); active != "" && runID != active {
			return false
		}
		return true
	}
	// Worker projection requires the complete (worker, active run, assignment, job)
	// relationship; missing or mismatched identities fail closed.
	if strings.TrimSpace(d.WorkerID) == "" {
		return false
	}
	activeRun := strings.TrimSpace(d.ActiveRunID)
	if activeRun == "" || runID != activeRun {
		return false
	}
	workerJob := strings.TrimSpace(d.WorkerJobID)
	subjectJob := strings.TrimSpace(s.JobID)
	if workerJob == "" || subjectJob == "" || subjectJob != workerJob {
		return false
	}
	return d.ReviewAssignments[assignID]
}

// reviewPathInReach asks for a path what projectroot.WorkerPathInReach asks. A
// path that several tasks share is out of reach when one of their folders is.
func (d Deps) reviewPathInReach(rootID, path string, taskRoots []string) bool {
	if rootID = strings.TrimSpace(rootID); rootID != "" {
		return d.VisibleRoots[rootID]
	}
	if len(taskRoots) == 0 {
		return projectroot.WorkerPathInReach(d.Roots, d.VisibleRoots, "", path)
	}
	return !slices.ContainsFunc(taskRoots, func(folder string) bool {
		return !projectroot.WorkerPathInReach(d.Roots, d.VisibleRoots, folder, path)
	})
}

func (d Deps) projectAuthorizedFacts(facts []ReviewSubjectFact) []ReviewSubjectFact {
	out := make([]ReviewSubjectFact, 0, len(facts))
	for _, f := range facts {
		hasPath := strings.TrimSpace(f.Path) != ""
		hasRoot := strings.TrimSpace(f.RootID) != ""
		if hasPath || hasRoot {
			if !d.reviewPathInReach(f.RootID, f.Path, f.TaskRoots) {
				continue
			}
		}
		// Legitimate rootless facts (both Path and RootID empty) are preserved.
		out = append(out, f)
	}
	return out
}

func (d Deps) projectAuthorizedCandidate(c ReviewSubjectCandidate) ReviewSubjectCandidate {
	out := ReviewSubjectCandidate{Revision: c.Revision, Summary: c.Summary, Items: nil}
	redacted := false
	for _, item := range c.Items {
		hasPath := strings.TrimSpace(item.Path) != ""
		hasRoot := strings.TrimSpace(item.RootID) != ""
		if hasPath || hasRoot {
			if !d.reviewPathInReach(item.RootID, item.Path, item.TaskRoots) {
				redacted = true
				continue
			}
		}
		out.Items = append(out.Items, item)
	}
	// Never carry an opaque summary across partial redaction.
	if redacted {
		out.Summary = ""
	}
	return out
}

// placedPath names a path with its folder, or alone when that is not recorded.
func placedPath(rootID, path string) string {
	if rootID == "" {
		return path
	}
	return rootID + ":" + path
}

func renderSubject(facts []ReviewSubjectFact, candidate ReviewSubjectCandidate) string {
	var lines []string
	if strings.TrimSpace(candidate.Summary) != "" {
		lines = append(lines, strings.TrimSpace(candidate.Summary))
	}
	for _, f := range facts {
		if f.Path != "" {
			lines = append(lines, fmt.Sprintf("%s (%s)", placedPath(f.RootID, f.Path), f.Kind))
		} else if f.Detail != "" {
			lines = append(lines, f.Detail)
		}
	}
	for _, item := range candidate.Items {
		if item.Path != "" {
			lines = append(lines, placedPath(item.RootID, item.Path))
		}
	}
	return strings.Join(lines, "\n")
}
