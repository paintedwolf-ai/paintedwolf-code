package store

import (
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScratchNameCollisionRetriesOnlyTheScratchAssignment(t *testing.T) {
	database := testdbfixture.Open(t, "scratch-collision.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sessions := NewSQL(database).Sessions
	ctx := t.Context()
	first, err := sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create first chat", err)
	colliding, found, err := sessions.NameFor(ctx, first.ID)
	testutil.FailErr(t, "read first assignment", err)
	if !found || colliding == "" {
		t.Fatal("first chat lacks a scratch assignment")
	}
	const second = "b84c9c56-cbfd-4a6b-a3c0-0370a00ffae4"
	const distinct = "ax6z43pqtw"
	params := db.InsertSessionParams{
		ID: second, RootSessionID: second, ProjectID: first.ProjectID,
		OwnerPersonID: first.OwnerPersonID, Posture: string(first.Posture), Status: string(first.Status),
		Mode:      db.NullString("agent"),
		CreatedAt: "2026-01-01T00:00:00Z", ActivityAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
	}
	q := db.New(database)
	picks := 0
	testutil.FailErr(t, "retry colliding name", insertSessionWithScratchName(ctx, q, params, func() string {
		picks++
		if picks == 1 {
			return colliding
		}
		return distinct
	}))
	id, found, err := sessions.SessionFor(ctx, distinct)
	testutil.FailErr(t, "reverse assignment", err)
	if picks != 2 || !found || id != second {
		t.Fatalf("scratch attempts=%d, second resolved to %q, found=%v", picks, id, found)
	}

	picks = 0
	err = insertSessionWithScratchName(ctx, q, params, func() string {
		picks++
		return "z234567abc"
	})
	if err == nil || picks != 1 {
		t.Fatalf("duplicate session ID returned %v after %d attempts", err, picks)
	}
}
