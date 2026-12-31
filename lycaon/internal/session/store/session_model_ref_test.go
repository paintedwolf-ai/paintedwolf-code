package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSessionStoreRequiresCompleteModelRef(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.core.db.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sessionStore := NewSQL(sqlDB)
	if _, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "provider", Model: "model"}, testdbseed.DefaultProjectID); err != nil {
		t.Fatalf("complete model ref Create failed: %v", err)
	}
	requests := map[string]api.CreateSessionRequest{
		"provider only": {ProviderID: "provider"},
		"model only":    {Model: "model"},
	}
	for requestName, req := range requests {
		t.Run(requestName, func(t *testing.T) {
			_, err := sessionStore.Sessions.Create(t.Context(), req, testdbseed.DefaultProjectID)
			if !errors.Is(err, ErrSessionModelRefIncomplete) {
				t.Fatalf("Create error = %v, want %v", err, ErrSessionModelRefIncomplete)
			}
		})
	}
}

func TestSessionSchemaRequiresCompleteModelRef(t *testing.T) {
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "store.core.db.db"))
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)

	now := time.Now().UTC().Format(time.RFC3339Nano)
	insertSession := func(providerID, model sql.NullString) error {
		_, err := sqlDB.ExecContext(t.Context(), `
			INSERT INTO sessions (
				id, project_id, owner_person_id, posture, provider_id, model, status, created_at, activity_at, updated_at, root_session_id, mode
			) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', ?, ?, 'idle', ?, ?, ?, ?1, 'agent')
		`, uuid.NewString(), testdbseed.DefaultProjectID, providerID, model, now, now, now)
		return err
	}

	// Accepted controls: both present and both absent.
	if err := insertSession(db.NullString("provider"), db.NullString("model")); err != nil {
		t.Fatalf("complete model ref insert failed: %v", err)
	}
	if err := insertSession(sql.NullString{}, sql.NullString{}); err != nil {
		t.Fatalf("empty model ref insert failed: %v", err)
	}

	refs := []struct {
		name       string
		providerID sql.NullString
		model      sql.NullString
	}{
		{name: "provider only", providerID: db.NullString("provider")},
		{name: "model only", model: db.NullString("model")},
	}
	for _, ref := range refs {
		err := insertSession(ref.providerID, ref.model)
		if err == nil {
			t.Fatalf("%s: incomplete model reference was inserted", ref.name)
		}
		if !strings.Contains(err.Error(), "CHECK constraint failed") {
			t.Fatalf("%s: error = %v, want CHECK constraint failure", ref.name, err)
		}
	}
}
