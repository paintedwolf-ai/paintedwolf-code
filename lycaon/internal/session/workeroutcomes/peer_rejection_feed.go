package workeroutcomes

import (
	"context"
	"reflect"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scopedstore"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

const peerRejectionFeedCap = 128

type peerRejectionEntry struct {
	note            inject.SiblingNote
	projectID       string
	workspaceRootID string
}

// PeerRejectionFeed records tool rejects that sibling workers should not repeat.
type PeerRejectionFeed struct {
	sessions interface {
		Get(context.Context, string) (*api.Session, error)
	}
	workers TaskReader
	mu      sync.RWMutex
	// entries bounds notes by root session.
	entries scopedstore.LRU[[]peerRejectionEntry]
}

func NewPeerRejectionFeed() *PeerRejectionFeed {
	return &PeerRejectionFeed{}
}

// RecordPeerToolReject stores a shareable structured rejection at root scope.
func (f *PeerRejectionFeed) RecordPeerToolReject(rootSessionID, agent, code, content string, facts guidance.ToolResultFacts) {
	f.recordScoped(rootSessionID, "", "", agent, code, content, facts)
}

func (f *PeerRejectionFeed) recordScoped(rootSessionID, projectID, workspaceRootID, agent, code, content string, facts guidance.ToolResultFacts) {
	if f == nil {
		return
	}
	rootSessionID = strings.TrimSpace(rootSessionID)
	if rootSessionID == "" {
		return
	}
	code = strings.TrimSpace(code)
	if !hintregistry.InFamily(code, hintregistry.FamilyPeerShared) {
		return
	}
	summary := peerRejectSummary(code, facts, content)
	ref := peerRejectRef(code, facts)
	if summary == "" {
		return
	}
	entry := peerRejectionEntry{
		note: inject.SiblingNote{
			Agent:   strings.TrimSpace(agent),
			Summary: summary,
			Ref:     ref,
		},
		projectID:       projectID,
		workspaceRootID: workspaceRootID,
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	list, _ := f.entries.Load(rootSessionID)
	if len(list) > 0 {
		last := list[len(list)-1]
		if last.note.Summary == entry.note.Summary && last.note.Ref == entry.note.Ref &&
			last.projectID == entry.projectID && last.workspaceRootID == entry.workspaceRootID {
			return
		}
	}
	list = append(list, entry)
	if len(list) > peerRejectionFeedCap {
		list = list[len(list)-peerRejectionFeedCap:]
	}
	f.entries.Store(rootSessionID, list)
}

// RecentForRoot returns the newest peer rejection notes for a coordinator root session.
func (f *PeerRejectionFeed) RecentForRoot(rootSessionID string, max int) []inject.SiblingNote {
	return f.recentMatching(rootSessionID, "", "", false, max)
}

// RecentForSession returns the newest peer rejection notes authorized for the
// recipient child session's root, project, and active workspace root scope.
func (f *PeerRejectionFeed) RecentForSession(ctx context.Context, childSessionID string, max int) []inject.SiblingNote {
	if f == nil || max <= 0 {
		return nil
	}
	childSessionID = strings.TrimSpace(childSessionID)
	if childSessionID == "" || f.sessions == nil {
		return nil
	}
	sess, err := f.sessions.Get(ctx, childSessionID)
	if err != nil || sess == nil {
		return nil
	}
	root := sessiontree.RootID(ctx, f.sessions, childSessionID)
	return f.recentMatching(root, sess.ProjectID, sess.WorkspaceRootID, true, max)
}

func (f *PeerRejectionFeed) recentMatching(rootSessionID, projectID, workspaceRootID string, checkScope bool, max int) []inject.SiblingNote {
	if f == nil || max <= 0 {
		return nil
	}
	rootSessionID = strings.TrimSpace(rootSessionID)
	if rootSessionID == "" {
		return nil
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	list, _ := f.entries.Load(rootSessionID)
	if len(list) == 0 {
		return nil
	}
	matched := make([]inject.SiblingNote, 0, len(list))
	for _, entry := range list {
		if checkScope && !recipientScopeAllows(entry, projectID, workspaceRootID) {
			continue
		}
		matched = append(matched, inject.SiblingNote{
			Agent:   entry.note.Agent,
			Summary: entry.note.Summary,
			Ref:     entry.note.Ref,
		})
	}
	if len(matched) == 0 {
		return nil
	}
	if len(matched) > max {
		matched = matched[len(matched)-max:]
	}
	return matched
}

func recipientScopeAllows(entry peerRejectionEntry, projectID, workspaceRootID string) bool {
	if entry.projectID != "" && entry.projectID != projectID {
		return false
	}
	if entry.workspaceRootID != "" && entry.workspaceRootID != workspaceRootID {
		return false
	}
	return true
}

func isReplacedFeedback(replaced []guidance.FeedbackReplacement, fb api.ToolFeedback) bool {
	for _, rep := range replaced {
		if rep.Code == fb.Code && reflect.DeepEqual(rep.Subject, fb.Subject) {
			return true
		}
	}
	return false
}

// matchingAuthorizedPath extracts the exact path from the feedback entry bound
// to code when that observation was neither replaced nor withheld.
func matchingAuthorizedPath(code string, facts guidance.ToolResultFacts) string {
	if facts.ContentReplaced {
		return ""
	}
	for _, fb := range facts.Feedback {
		if fb.Code != code || fb.AdvisoryInlineOnly || isReplacedFeedback(facts.ReplacedFeedback, fb) {
			continue
		}
		if p, ok := fb.Details["path"].(string); ok && p != "" {
			return p
		}
	}
	return ""
}

// peerRejectSummary builds an authorized structured summary without falling back
// to raw rejection content or leaking denied/outside paths.
func peerRejectSummary(code string, facts guidance.ToolResultFacts, _ string) string {
	code = strings.TrimSpace(code)
	props := hintregistry.PropertiesOf(code)
	switch {
	case props.Has(hintregistry.FamilyPathNotFound):
		if path := matchingAuthorizedPath(code, facts); path != "" {
			return code + ": " + path + " does not exist in project scope"
		}
		return "Requested path does not exist in project scope"
	case code == policycode.SurveyPathEscape.String():
		return "Path outside authorized project root was refused"
	case props.Has(hintregistry.FamilyRepeatedCall):
		return "Identical tool call blocked — do not replay the same args"
	default:
		return ""
	}
}

func peerRejectRef(code string, facts guidance.ToolResultFacts) string {
	code = strings.TrimSpace(code)
	if hintregistry.InFamily(code, hintregistry.FamilyPathNotFound) {
		if path := matchingAuthorizedPath(code, facts); path != "" {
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
	m.recordScoped(root, sess.ProjectID, sess.WorkspaceRootID, agent, code, content, facts)
}

func (m *PeerRejectionFeed) SetSources(sessions interface {
	Get(context.Context, string) (*api.Session, error)
}, workers TaskReader) {
	m.sessions = sessions
	m.workers = workers
}
