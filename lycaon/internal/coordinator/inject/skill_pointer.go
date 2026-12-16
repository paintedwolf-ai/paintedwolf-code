package inject

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/prompts"
)

// RenderSkillPointerBlock renders the one-line note naming the skill a
// turn's first loadable tool call fitted, when the fit was not confident
// enough to read the body unasked.
func RenderSkillPointerBlock(ctx context.Context, renderer *prompts.InjectRenderer, reader prompts.Reader, sessionID, profileID string, pointer turnload.SkillRank) (string, error) {
	surface := "worker"
	if profileID == prompts.CoordinatorProfileID {
		surface = "coordinator"
	}
	block, err := anchor.RenderInformWithReader(ctx, anchor.InjectSkillPointer,
		anchor.MatchContext{Surface: surface, Profile: profileID, SessionID: sessionID}, renderer, reader,
		map[string]any{"skill_name": pointer.Name, "skill_read_call": skillReadCall(pointer.Name, "")})
	return strings.TrimSpace(block), err
}

// skillReadCall is the skills_read call for skill, or for one of its
// resources when resource is set.
func skillReadCall(skill, resource string) hostsyntax.ToolCall {
	args := map[string]any{"need": skill}
	if resource != "" {
		args["resource"] = resource
	}
	return hostsyntax.NewToolCall("skills_read", args, false)
}
