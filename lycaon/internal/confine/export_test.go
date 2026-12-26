package confine

import (
	"os"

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

// BuildSeatbeltProfile renders the validated profile with its path parameters
// resolved inline for structural assertions.
func BuildSeatbeltProfile(c Confinement) (string, error) {
	c, err := validateProfileInputs(c)
	if err != nil {
		return "", err
	}
	profile, err := renderSeatbeltProfile(c, socketref.Platform())
	if err != nil {
		return "", err
	}
	return profile.expandForInspection(), nil
}
