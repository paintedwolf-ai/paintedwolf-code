package inject

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
)

// RenderSkillPointerBlock renders the one-line note naming a skill that fits
// the turn and whose body the turn is not sent: the fit was not confident
// enough to read it unasked, or its procedure stands above.
func RenderSkillPointerBlock(ctx context.Context, renderer *prompts.InjectRenderer, reader prompts.Reader, sessionID, profileID string, pointer turnload.SkillRank, procedureAbove bool) (string, error) {
	surface := "worker"
	if profileID == prompts.CoordinatorProfileID {
		surface = "coordinator"
	}
	block, err := anchor.RenderInformWithReader(ctx, anchor.InjectSkillPointer,
		anchor.MatchContext{Surface: surface, Profile: profileID, SessionID: sessionID}, renderer, reader,
		map[string]any{"skill_name": pointer.Name, "procedure_above": procedureAbove})
	return strings.TrimSpace(block), err
}
