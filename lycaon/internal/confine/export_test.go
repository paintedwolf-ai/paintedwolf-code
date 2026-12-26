package confine

import (
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/socketref"
)

// LineageMarkerForTest returns the descendant marker a confined launch hands its
// child, so a test can start a descendant without a full spawn.
func LineageMarkerForTest(c *Confinement) *os.File {
	if c == nil {
		return nil
	}
	return c.lineage.ChildFile()
}

// expandForInspection substitutes parameter references with quoted literals for
// structural profile assertions in tests.
func (p sbplProfile) expandForInspection() string {
	if len(p.Params) == 0 {
		return p.Source
	}
	pairs := make([]string, 0, len(p.Params))
	for i := 0; i+1 < len(p.Params); i += 2 {
		pairs = append(pairs, `(param "`+p.Params[i]+`")`, sbplString(p.Params[i+1]))
	}
	return strings.NewReplacer(pairs...).Replace(p.Source)
}

// BuildSeatbeltProfile renders the validated profile with its path parameters
// resolved inline for structural assertions.
func BuildSeatbeltProfile(c Confinement) (string, error) {
	c, err := validateProfileInputs(c)
	if err != nil {
		return "", err
	}
	profile, err := renderSeatbeltProfile(c, socketref.Platform(), &sbplPathRuleWriter{})
	if err != nil {
		return "", err
	}
	return profile.expandForInspection(), nil
}
