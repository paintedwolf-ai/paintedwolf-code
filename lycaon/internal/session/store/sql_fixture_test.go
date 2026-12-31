package store

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
)

func newSQLTestStore(t *testing.T, projectIDs ...string) *Repositories {
	t.Helper()
	database := testdbfixture.Open(t, "sessions.db")
	if len(projectIDs) == 0 {
		projectIDs = []string{testdbseed.DefaultProjectID}
	}
	for _, id := range projectIDs {
		testdbseed.InsertProjectRoot(t, database, id, t.TempDir())
	}
	return NewSQL(database)
}

// externalCustody returns the addresses that any of paths came from.
func externalCustody(ctx context.Context, store *Repositories, sessionID, projectDir string, paths ...string) ([]string, error) {
	custody, err := store.Evidence.ExternalCustody(ctx, sessionID, projectDir, "")
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, path := range paths {
		urls = append(urls, custody.Of(path, nil).URLs...)
	}
	return urls, nil
}
