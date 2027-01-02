// Package storetest constructs isolated SQL session stores.
package storetest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// New opens a store with one attached root for each requested project.
func New(t *testing.T, projectIDs ...string) *store.Repositories {
	t.Helper()
	database := testdbfixture.Open(t, "sessions.db")
	for _, id := range projectIDs {
		testdbseed.InsertProjectRoot(t, database, id, t.TempDir())
	}
	return store.NewSQL(database)
}

// SetAgentType binds a stored session to an agent profile.
func SetAgentType(t testing.TB, repositories *store.Repositories, id, agentType string) {
	t.Helper()
	testutil.FailErr(t, "set agent type", repositories.Sessions.UpdateSession(t.Context(), id, func(session *api.Session) {
		session.AgentType = agentType
	}))
}
