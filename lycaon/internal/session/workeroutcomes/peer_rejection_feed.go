package workeroutcomes

import (
	"context"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/scopedstore"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

const peerRejectionFeedCap = 128

var peerShareRejectCodes = map[string]struct{}{
	"READ_PATH_NOT_FOUND": {},
	"SURVEY_PATH_ESCAPE":  {},
	"DOOM_LOOP_REPEAT":    {},
}

// PeerRejectionFeed records tool rejects that sibling workers should not repeat.
type PeerRejectionFeed struct {
	sessions interface {
		Get(context.Context, string) (*api.Session, error)
	}
	workers TaskReader
	mu      sync.RWMutex
	// entries bounds notes by root session.
	entries scopedstore.LRU[[]inject.SiblingNote]
}

func NewPeerRejectionFeed() *PeerRejectionFeed {
	return &PeerRejectionFeed{}
}

// RecordPeerToolReject stores a shareable structured rejection.
func (f *PeerRejectionFeed) RecordPeerToolReject(rootSessionID, agent, code, content string, facts guidance.ToolResultFacts) {
	if f == nil {
		return
	}
	rootSessionID = strings.TrimSpace(rootSessionID)
	if rootSessionID == "" {
		return
	}
	code = strings.TrimSpace(code)
	if _, ok := peerShareRejectCodes[code]; !ok {
		return
	}
	summary := peerRejectSummary(code, facts, content)
	ref := peerRejectRef(code, facts)
	if summary == "" {
		return
	}
	note := inject.SiblingNote{
		Agent:   strings.TrimSpace(agent),
		Summary: summary,
		Ref:     ref,
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	list, _ := f.entries.Load(rootSessionID)
	if len(list) > 0 {
		last := list[len(list)-1]
		if last.Summary == note.Summary && last.Ref == note.Ref {
			return
		}
	}
	list = append(list, note)
	if len(list) > peerRejectionFeedCap {
		list = list[len(list)-peerRejectionFeedCap:]
	}
	f.entries.Store(rootSessionID, list)
}

// RecentForRoot returns the newest peer rejection notes for a coordinator root session.
func (f *PeerRejectionFeed) RecentForRoot(rootSessionID string, max int) []inject.SiblingNote {
	if f == nil || max <= 0 {
		return nil
	}
	rootSessionID = strings.TrimSpace(rootSessionID)
	f.mu.RLock()
	defer f.mu.RUnlock()
	list, _ := f.entries.Load(rootSessionID)
	if len(list) == 0 {
		return nil
	}
	start := len(list) - max
	if start < 0 {
		start = 0
	}
	out := make([]inject.SiblingNote, 0, len(list)-start)
	for _, note := range list[start:] {
		out = append(out, inject.SiblingNote{
			Agent:   note.Agent,
			Summary: note.Summary,
			Ref:     note.Ref,
		})
	}
	return out
}

func pathFromFacts(facts guidance.ToolResultFacts) string {
	for _, fb := range facts.Feedback {
		if p, ok := fb.Details["path"].(string); ok && strings.TrimSpace(p) != "" {
			return strings.TrimSpace(p)
		}
	}
	return ""
}

func authorizedProjectRelativePath(facts guidance.ToolResultFacts) string {
	p := pathFromFacts(facts)
	if p == "" || filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return ""
	}
	cleaned := filepath.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return p
}

// peerRejectSummary builds an authorized structured summary without falling back
// to raw rejection content or leaking denied/outside paths.
func peerRejectSummary(code string, facts guidance.ToolResultFacts, _ string) string {
	code = strings.TrimSpace(code)
	switch code {
	case "READ_PATH_NOT_FOUND":
		if path := authorizedProjectRelativePath(facts); path != "" {
			return code + ": " + path + " does not exist in project scope"
		}
		return ""
	case "SURVEY_PATH_ESCAPE":
		return "Path outside authorized project root was refused"
	case "DOOM_LOOP_REPEAT":
		return "Identical tool call blocked — do not replay the same args"
	default:
		return ""
	}
}

func peerRejectRef(code string, facts guidance.ToolResultFacts) string {
	code = strings.TrimSpace(code)
	if code == "READ_PATH_NOT_FOUND" {
		if path := authorizedProjectRelativePath(facts); path != "" {
			return path
		}
	}
	return code
}

func (m *PeerRejectionFeed) RecordForChild(ctx context.Context, childSessionID, code, content string, facts guidance.ToolResultFacts) {
	if m == nil || m.sessions == nil {
		return
	}
	childSessionID = strings.TrimSpace(childSessionID)
	if childSessionID == "" {
		return
	}
	sess, err := m.sessions.Get(ctx, childSessionID)
	if err != nil || sess == nil || !sess.IsWorkerChild() {
		return
	}
	root := sessiontree.RootID(ctx, m.sessions, childSessionID)
	agent := strings.TrimSpace(sess.AgentType)
	if m.workers != nil {
		if task, ok := m.workers.Get(workercontext.Job(ctx)); ok && task != nil {
			if id := strings.TrimSpace(task.ID); id != "" {
				agent = id
			}
		}
	}
	m.RecordPeerToolReject(root, agent, code, content, facts)
}

func (m *PeerRejectionFeed) SetSources(sessions interface {
	Get(context.Context, string) (*api.Session, error)
}, workers TaskReader) {
	m.sessions = sessions
	m.workers = workers
}
