package turnload

import (
	"strings"

	"github.com/lycaon/lycaon/internal/skills"
)

// SkillPointer names the skill a turn is told about in one line. The model
// reads its procedure itself, when it fits.
type SkillPointer struct {
	Name string `json:"name"`
	// Purpose is the skill's own description.
	Purpose string  `json:"purpose,omitempty"`
	Score   float64 `json:"score"`
	// Tool names the loadable tool whose first call selected the skill;
	// empty when the turn's opening decision selected it.
	Tool string `json:"tool,omitempty"`
}

// Point returns the clear choice of a ranking as a pointer into roster.
func (r Ranking) Point(roster []skills.Skill, spec SkillPointerSpec, tool string) *SkillPointer {
	top, ok := r.Select(spec.PointerAt, spec.Margin)
	if r.Skipped != "" || !ok {
		return nil
	}
	for _, sk := range roster {
		if sk.Name == top.Name {
			return &SkillPointer{Name: sk.Name, Purpose: strings.Join(strings.Fields(sk.Description), " "), Score: top.Score, Tool: strings.TrimSpace(tool)}
		}
	}
	return nil
}
