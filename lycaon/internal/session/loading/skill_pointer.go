package loading

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/pkg/api"
)

// SkillPointer is the skill the session's turn is told about.
func (m *Service) SkillPointer(sessionID string) *turnload.SkillPointer {
	return m.Ledger.Pointer(sessionID)
}

// SkillTurn names the message that opened the turn the skill was named in.
func (m *Service) SkillTurn(sessionID string) string {
	return m.Ledger.TurnMessageID(sessionID)
}

func (m *Service) selectSkill(ctx context.Context, sess *api.Session, profileID, text string, decision *Decision) {
	if decision.decision.Failure.RequiresFullCatalog() || decision.catalog.Turn.Skills.PointerAt <= 0 || m.skills == nil {
		return
	}
	roots, err := m.Workspace.Paths(ctx, sess)
	if err != nil {
		return
	}
	reader, err := m.decisionReader(ctx, sess, profileID, decision)
	if err != nil {
		return
	}
	roster, _ := m.skills(ctx, sess, profileID, roots)
	roster = eligibleSkillsForReader(roster, reader)
	decision.ranking = turnload.RankSkills(ctx, m.Decider(), decision.catalog.Turn.Deadline(), text, roster)
	decision.pointer = decision.ranking.Point(roster, decision.catalog.Turn.Skills, "")
}

// decisionReader projects the request this decision's loads would carry: its
// floor and every loaded tool offered.
func (m *Service) decisionReader(ctx context.Context, sess *api.Session, profileID string, decision *Decision) (prompts.Reader, error) {
	if m == nil || m.hostFacts == nil {
		return prompts.Reader{}, fmt.Errorf("turn load: session host facts not configured")
	}
	if profileID == "" {
		return prompts.Reader{}, fmt.Errorf("skill choice: profile id required")
	}
	var host prompts.HostFacts
	if decision.workerHost != nil {
		host = *decision.workerHost
	} else {
		var err error
		host, err = m.hostFacts(ctx, sess, profileID)
		if err != nil {
			return prompts.Reader{}, err
		}
	}
	loaded := nameSet(decision.loadable)
	if m.Ledger != nil && sess != nil {
		for name := range m.Ledger.Active(sess.ID) {
			loaded[name] = true
		}
	}
	for name := range decision.decision.Tools {
		loaded[name] = true
	}
	loadable := sortedToolSet(loaded)
	surfaceID := ""
	if decision.host == promptunit.HostCoordinator || guard.IsCoordinatorProfile(profileID) {
		if cand := strings.TrimSpace(decision.state.Surface); prompts.IsCoordinatorSurfaceID(cand) {
			surfaceID = cand
		}
	}
	plan := toolsurface.Compile(decision.floor, loadable).Promote(loadable...)
	return prompts.NewReader(host, prompts.TurnProjection{
		ProfileID: profileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   plan.ImmediateNames(),
	})
}

// eligibleSkillsForReader lists the skills the reader can open and follow.
func eligibleSkillsForReader(roster []skills.Skill, reader prompts.Reader) []skills.Skill {
	if !slices.Contains(reader.Offered(), "skills_read") {
		return nil
	}
	out := make([]skills.Skill, 0, len(roster))
	for _, sk := range roster {
		if toolvocab.SkillToolsOfferedForReader(sk, reader) {
			out = append(out, sk)
		}
	}
	return out
}
