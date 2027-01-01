package workerroster

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/pkg/api"
)

// ShownQuestions remembers, per coordinator session, the pending questions
// the latest request showed. An answer must name a question its request
// showed, so one written before the question arrived is refused.
type ShownQuestions struct {
	mu        sync.Mutex
	bySession map[string]map[string]string
}

// NewShownQuestions returns an empty record.
func NewShownQuestions() *ShownQuestions {
	return &ShownQuestions{bySession: map[string]map[string]string{}}
}

func questionFingerprint(req api.WorkerDecisionRequest) string {
	raw, err := json.Marshal(req)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *ShownQuestions) record(sessionID string, rows []Row) {
	shown := map[string]string{}
	for _, row := range rows {
		if row.asked != nil {
			shown[row.askedJob] = questionFingerprint(*row.asked)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bySession[strings.TrimSpace(sessionID)] = shown
}

// Has reports whether the session's latest request showed req as the question of
// jobID.
func (s *ShownQuestions) Has(sessionID, jobID string, req api.WorkerDecisionRequest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	fingerprint, shown := s.bySession[strings.TrimSpace(sessionID)][jobID]
	return shown && fingerprint == questionFingerprint(req)
}
