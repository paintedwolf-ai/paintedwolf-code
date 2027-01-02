// Package storetest constructs isolated SQL session stores.
package storetest

import (
	"context"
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

// With is the change that stores msg as the new contents of a message.
func With(msg api.Message) store.MessageChange {
	return func(current *api.Message) (bool, error) {
		*current = msg
		return true, nil
	}
}

// ReplaceMessage stores msg as the new contents of a message.
func ReplaceMessage(ctx context.Context, transcript store.TranscriptRepository, sessionID, messageID string, msg api.Message) (api.Message, error) {
	stored, _, err := transcript.ChangeMessage(ctx, sessionID, messageID, With(msg))
	return stored, err
}
