package inject

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/prompts"
)

func RenderSkillProcedureBlock(ctx context.Context, renderer *prompts.InjectRenderer, reader prompts.Reader, sessionID, profileID string, preload turnload.SkillPreload) (string, error) {
	surface := "worker"
	if profileID == prompts.CoordinatorProfileID {
		surface = "coordinator"
	}
	var skillBody any = strings.TrimSpace(preload.Body)
	if pongoplain.ObservingOutput(ctx) && skillBody.(string) != "" {
		skillBody = pongoplain.ComposedAuthoredCopy(skillBody.(string), nil, nil)
	}
	block, err := anchor.RenderInformWithReader(ctx, anchor.InjectSkillProcedure,
		anchor.MatchContext{Surface: surface, Profile: profileID, SessionID: sessionID}, renderer, reader,
		map[string]any{
			"skill_name":      preload.Name,
			"skill_body":      skillBody,
			"trigger_tool":    preload.Tool,
			"skill_resources": preload.Resources,
			// The reader puts one of the listed files in place of the path.
			"skill_resource_call": skillReadCall(preload.Name, "relative/path"),
		})
	return strings.TrimSpace(block), err
}
