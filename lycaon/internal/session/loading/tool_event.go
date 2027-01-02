package loading

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// ObserveToolCall records a tool call and ranks tool-event skills on the
// turn's first non-skipped loadable tool.
func (m *Service) ObserveToolCall(ctx context.Context, sess *api.Session, tctx tools.ToolContext, tool string) {
	if m == nil || sess == nil {
		return
	}
	m.Ledger.Use(sess.ID, tool)
	m.readSkillForTool(ctx, sess, tctx, tool)
}

func (m *Service) readSkillForTool(ctx context.Context, sess *api.Session, tctx tools.ToolContext, tool string) {
	if m.skillBody == nil || m.skills == nil || m.Ledger.FullCatalog(sess.ID) {
		return
	}
	catalog, err := turnload.LoadCatalog()
	if err != nil || (catalog.ToolEvent.ReadAt <= 0 && catalog.ToolEvent.PointerAt <= 0) || catalog.ToolEvent.Skips(tool) {
		return
	}
	request, ok := m.Ledger.ClaimToolEvent(sess.ID, tool)
	if !ok {
		return
	}
	started := time.Now()
	roots, err := m.Workspace.Paths(ctx, sess)
	if err != nil {
		return
	}
	roster, _, err := m.skills(ctx, sess, tctx.Identity.Agent, roots)
	if err != nil {
		turnLoadLog.Warn("tool event skill roster load failed", "session_id", sess.ID, "tool", tool, "error", err)
		return
	}
	if reader := tctx.Turn.Reader; reader.Valid() {
		roster = eligibleSkillsForReader(roster, reader)
	} else {
		turnLoadLog.Warn("tool event has no request reader; skills withheld", "session_id", sess.ID, "tool", tool)
		roster = nil
	}
	if sess.IsWorkerChild() {
		ctx = toolpolicy.WithPythonSource(ctx, toolcontract.PythonSource{
			Worker: true, OnBranch: tctx.Source.WorkerBranchRoot != "", ReadOnly: tctx.Source.ReadOnly,
		})
	}
	card := turnload.ToolCard{Name: tool, Description: m.toolDescription(ctx, sess, tctx.Identity.Agent, tctx.Turn.TurnSurfaceID, tool)}
	finishDeciding := m.beginDeciding(ctx, sess, sess.ID, api.TurnLoadTriggerToolEvent, tctx.Identity.ToolCallID)
	outcome := turnload.RankToolEvent(ctx, m.Decider(), catalog.ToolEvent, request, card, roster)
	finishDeciding()
	m.Ledger.ExposeCatalog(sess.ID, outcome.Ranking.Failure)
	var preload *turnload.SkillPreload
	switch {
	case outcome.Read != nil:
		preload = m.renderToolEventSkill(ctx, sess.ID, tctx, tool, *outcome.Read, roster)
	case outcome.Pointer != nil:
		m.Ledger.SetPointer(sess.ID, outcome.Pointer)
	}
	stateSurface := strings.TrimSpace(tctx.Turn.TurnSurfaceID)
	if stateSurface == "" {
		stateSurface = strings.TrimSpace(tctx.Identity.Agent)
	}
	m.recordTurnLoad(ctx, sess, sess.ID, store.TurnLoadReceipt{
		Trigger:    store.TurnLoadTriggerToolEvent,
		ToolCallID: tctx.Identity.ToolCallID,
		SurfaceID:  stateSurface,
		Engine:     transcript.EngineLabel(outcome.Engine),
		StateJSON:  marshalJSON(map[string]any{"need": turnload.BoundUser(outcome.Need, catalog.State.UserTextChars), "surface": stateSurface, "tool": tool}),
		Decisions:  marshalJSON(map[string]any{"tool_event": outcome, "preloaded_skill": preloadIdentity(preload)}),
		ElapsedMs:  time.Since(started).Milliseconds(),
		Abstained:  outcome.Abstained,
		Reason:     outcome.Reason,
	})
	turnLoadLog.Info("tool event decided",
		"session_id", sess.ID,
		"tool", tool,
		"read", outcome.Read != nil,
		"pointer", outcome.Pointer != nil,
		"skills", outcome.Names(),
		"abstained", outcome.Abstained,
		"elapsed_ms", time.Since(started).Milliseconds())
}

func sortedToolSet(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// renderToolEventSkill renders the selected skill's body into the turn ledger.
func (m *Service) renderToolEventSkill(ctx context.Context, sessionID string, tctx tools.ToolContext, tool string, read turnload.SkillRank, roster []skills.Skill) *turnload.SkillPreload {
	for i := range roster {
		if roster[i].Name != read.Name {
			continue
		}
		body, err := m.skillBody(ctx, tctx, roster[i])
		if err != nil {
			turnLoadLog.Warn("tool event skill render failed", "skill", read.Name, "tool", tool, "error", err)
			return nil
		}
		if strings.TrimSpace(body) == "" {
			return nil
		}
		preload := &turnload.SkillPreload{
			Name:      read.Name,
			Score:     read.Score,
			Body:      body,
			Tool:      tool,
			Resources: append([]string(nil), roster[i].Resources...),
		}
		m.Ledger.SetPreload(sessionID, preload)
		return preload
	}
	return nil
}

// toolDescription returns the policy description for tool on profileID.
func (m *Service) toolDescription(ctx context.Context, sess *api.Session, profileID, surfaceID, tool string) string {
	if m == nil || m.policy == nil {
		return ""
	}
	policy := m.policy()
	if policy == nil {
		return ""
	}
	listCtx := ctx
	if guard.IsCoordinatorProfile(profileID) && surfaceID != "" {
		listCtx = toolpolicy.WithCoordinatorSurface(ctx, surfaceID)
	}
	metas, err := policy.ListForPrompt(listCtx, sess, profileID)
	if err != nil {
		turnLoadLog.Warn("tool description unreadable", "session_id", sess.ID, "tool", tool, "error", err)
		return ""
	}
	for _, meta := range metas {
		if meta.Name == tool {
			return meta.Description
		}
	}
	return ""
}
