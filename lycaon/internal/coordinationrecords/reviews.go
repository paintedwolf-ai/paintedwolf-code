package coordinationrecords

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

func (d Deps) readReviewRuns(ctx context.Context, req recordrelations.Request) ([]recordrelations.ReviewRunsRow, []recordrelations.Incomplete, error) {
	if d.ActiveRunErr != nil {
		return nil, nil, d.ActiveRunErr
	}
	runs, err := d.Reviews.Runs(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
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
	return out, nil, nil
}

func (d Deps) readReviewAssignments(ctx context.Context, req recordrelations.Request) ([]recordrelations.ReviewAssignmentsRow, []recordrelations.Incomplete, error) {
	if d.ActiveRunErr != nil {
		return nil, nil, d.ActiveRunErr
	}
	if d.IsWorker {
		return nil, nil, nil
	}
	items, err := d.Reviews.Assignments(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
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
	return out, nil, nil
}

func (d Deps) readReviewSubjects(ctx context.Context, req recordrelations.Request) ([]recordrelations.ReviewSubjectsRow, []recordrelations.Incomplete, error) {
	if d.ActiveRunErr != nil {
		return nil, nil, d.ActiveRunErr
	}
	if d.IsWorker && !recordrelations.AsksWorkerRecordByID(recordrelations.ReviewSubjects, req) {
		// Fail closed: worker review projection requires complete worker, job,
		// active-run, and assignment identities; missing any identity never broadens scope.
		// Missing WorkerID or ReviewAssignments is reported as withheld by Reach.withholdsRelation;
		// missing WorkerJobID or ActiveRunID is reported here so a reviewer whose chat run
		// ended never sees an empty table that looks complete.
		if strings.TrimSpace(d.WorkerID) == "" || len(d.ReviewAssignments) == 0 {
			return nil, nil, nil
		}
		if strings.TrimSpace(d.WorkerJobID) == "" || strings.TrimSpace(d.ActiveRunID) == "" {
			return nil, d.gap(recordrelations.ReasonWithheld, true), nil
		}
	}
	items, err := d.Reviews.Subjects(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	filterAssign, _ := req.Equal["assignment_id"].(string)
	out := make([]recordrelations.ReviewSubjectsRow, 0, len(items))
	hidden := false
	unreadable := false
	excludedByID := false
	for _, s := range items {
		if strings.TrimSpace(s.RunID) == "" || strings.TrimSpace(s.AssignmentID) == "" {
			if !d.IsWorker {
				unreadable = true
			}
			continue
		}
		if filterAssign != "" && s.AssignmentID != filterAssign {
			continue
		}
		if !d.reviewSubjectPermitted(s) {
			if d.IsWorker && recordrelations.MatchesRequestedWorkerRecordID(recordrelations.ReviewSubjects, req, s.AssignmentID) {
				excludedByID = true
			}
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
	var gaps []recordrelations.Incomplete
	if withheld := recordrelations.WithheldWorkerRecord(recordrelations.ReviewSubjects, req, excludedByID); len(withheld) > 0 {
		gaps = append(gaps, withheld...)
	} else {
		gaps = append(gaps, d.gap(recordrelations.ReasonWithheld, hidden)...)
	}
	gaps = append(gaps, d.gap(recordrelations.ReasonUnreadable, unreadable)...)
	return out, gaps, nil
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
	// Worker projection requires the caller's topology permission plus matching
	// active run and worker job identities; missing or mismatched identities fail closed.
	if !d.topology().CanSeeCoordinationRow(recordrelations.ReviewSubjects, d.WorkerID, assignID) {
		return false
	}
	activeRun := strings.TrimSpace(d.ActiveRunID)
	if activeRun == "" || runID != activeRun {
		return false
	}
	workerJob := strings.TrimSpace(d.WorkerJobID)
	subjectJob := strings.TrimSpace(s.JobID)
	return workerJob != "" && subjectJob != "" && subjectJob == workerJob
}

// reviewPathInReach reports whether a bound path is in a folder in reach. A path
// that several tasks or scans share is out of reach when one of their folders
// is. With no folder recorded, nothing says that it is out of reach.
func (d Deps) reviewPathInReach(p ReviewPath) bool {
	if p.Withheld {
		return false
	}
	if p.RootID != "" {
		return d.VisibleRoots[p.RootID]
	}
	return !slices.ContainsFunc(p.Folders, func(folder string) bool { return !d.VisibleRoots[folder] })
}

func (d Deps) projectAuthorizedFacts(facts []ReviewSubjectFact) []ReviewSubjectFact {
	out := make([]ReviewSubjectFact, 0, len(facts))
	for _, f := range facts {
		if d.reviewPathInReach(f.ReviewPath) {
			out = append(out, f)
		}
	}
	return out
}

func (d Deps) projectAuthorizedCandidate(c ReviewSubjectCandidate) ReviewSubjectCandidate {
	out := ReviewSubjectCandidate{Revision: c.Revision, Summary: c.Summary, Items: nil}
	for _, item := range c.Items {
		if d.reviewPathInReach(item.ReviewPath) {
			out.Items = append(out.Items, item)
		}
	}
	// Never carry an opaque summary across partial redaction.
	if len(out.Items) < len(c.Items) {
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
