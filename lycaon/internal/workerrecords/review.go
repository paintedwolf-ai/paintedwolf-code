package workerrecords

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ReviewSubject is the sealed result a reviewer reads: the result, the round
// that produced it, its worker and the checkpoint its changes are.
type ReviewSubject struct {
	ResultID     string `json:"result_id"`
	WorkerID     string `json:"worker_id"`
	JobID        string `json:"job_id"`
	CheckpointID string `json:"checkpoint_id"`
}

var ErrReviewSubjectUnreadable = errors.New("unreadable review subject")

// Only an absent subject permits an ordinary read of the project.
func DecodeReviewSubject(jobID, raw string) (ReviewSubject, bool, error) {
	if raw == "" {
		return ReviewSubject{}, false, nil
	}
	var s ReviewSubject
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return ReviewSubject{}, false, fmt.Errorf("%w for job %s: %w", ErrReviewSubjectUnreadable, jobID, err)
	}
	if strings.TrimSpace(s.ResultID) == "" || strings.TrimSpace(s.CheckpointID) == "" {
		return ReviewSubject{}, false, fmt.Errorf("%w for job %s: missing result or checkpoint", ErrReviewSubjectUnreadable, jobID)
	}
	return s, true, nil
}

func (r Round) Subject() (ReviewSubject, bool, error) {
	return DecodeReviewSubject(r.JobID, r.ReviewSubject)
}
