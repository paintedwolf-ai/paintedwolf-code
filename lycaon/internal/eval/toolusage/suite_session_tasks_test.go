package toolusage

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSessionTaskProjectsCanBePrepared(t *testing.T) {
	suite, err := LoadSuite("../../../test/fixtures/eval/session-query-tasks.json")
	testutil.FailErr(t, "load session tasks", err)
	for _, spec := range suite.Cases {
		t.Run(spec.ID, func(t *testing.T) {
			project := t.TempDir()
			_, err := snapshotFixture(filepath.Join(suite.root, spec.Project), project)
			testutil.FailErr(t, "copy project", err)
			// A project procedure that does not load would turn its task into a guess.
			procedures, err := filepath.Glob(filepath.Join(project, ".paintedwolf", "skills", "*", "SKILL.md"))
			testutil.FailErr(t, "find project procedures", err)
			loaded, notes := skills.DiscoverProject([]string{project})
			if len(loaded) != len(procedures) || len(notes) != 0 {
				t.Fatalf("loaded %d of %d project procedures: %+v", len(loaded), len(procedures), notes)
			}
		})
	}
}
