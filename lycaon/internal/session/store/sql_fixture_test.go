package store

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
)

const testFolder = "folder"

// inFolder names a file in the first folder of a test project.
func inFolder(rel string) evidence.OriginFile { return evidence.FileInRoot(testFolder, rel) }

func newSQLTestStore(t *testing.T, projectIDs ...string) *Repositories {
	t.Helper()
	database := testdbfixture.Open(t, "sessions.db")
	if len(projectIDs) == 0 {
		projectIDs = []string{testdbseed.DefaultProjectID}
	}
	for i, id := range projectIDs {
		rootID := testFolder
		if i > 0 {
			rootID = testFolder + "-" + id
		}
		testdbseed.InsertProjectRootWithID(t, database, id, rootID, t.TempDir())
	}
	return NewSQL(database)
}

// externalCustody returns the outside content that any of paths holds, each as the
// session writes it.
func externalCustody(ctx context.Context, store *Repositories, sessionID string, paths ...string) (evidence.ExternalContent, error) {
	custody, err := store.Evidence.ExternalCustody(ctx, sessionID, "")
	if err != nil {
		return evidence.ExternalContent{}, err
	}
	roots, err := evidenceCitationRoots(ctx, store.core.queries, sessionID)
	if err != nil {
		return evidence.ExternalContent{}, err
	}
	var content evidence.ExternalContent
	for _, path := range paths {
		content.Add(custody.Of(roots.OriginFile(sessionID, path), nil))
	}
	return content, nil
}
