package store

import (
	"context"
	"database/sql"
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// competingCommit commits another writer's change just before the next write
// transaction begins.
type competingCommit struct {
	db.ReadHandle
	commit func()
}

func (c *competingCommit) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if commit := c.commit; commit != nil {
		c.commit = nil
		commit()
	}
	return c.ReadHandle.BeginTx(ctx, opts)
}

type sessionChange struct {
	name  string
	write func(context.Context, SessionRepository, string) error
	want  func(*api.Session)
}

func updateChange(name string, change func(*api.Session)) sessionChange {
	return sessionChange{name: name, want: change, write: func(ctx context.Context, sessions SessionRepository, id string) error {
		return sessions.UpdateSession(ctx, id, change)
	}}
}

func TestSessionWritersKeepEachOthersFields(t *testing.T) {
	archivedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	changes := []sessionChange{
		{
			name: "posture",
			want: func(s *api.Session) { s.Posture = api.SessionPostureBuild },
			write: func(ctx context.Context, sessions SessionRepository, id string) error {
				tx, err := sessions.DB().BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if err := sessions.SetPostureTx(ctx, tx, id, api.SessionPostureBuild); err != nil {
					return err
				}
				return tx.Commit()
			},
		},
		{
			name: "status",
			want: func(s *api.Session) { s.Status = api.SessionStatusBusy },
			write: func(ctx context.Context, sessions SessionRepository, id string) error {
				return sessions.SetSessionStatus(ctx, id, api.SessionStatusBusy)
			},
		},
		{
			name: "title",
			want: func(s *api.Session) { s.Title = "Named chat" },
			write: func(ctx context.Context, sessions SessionRepository, id string) error {
				_, err := sessions.UpdateTitleIfUnset(ctx, id, "Named chat")
				return err
			},
		},
		updateChange("model", func(s *api.Session) { s.ProviderID, s.Model = "provider", "model" }),
		updateChange("agent type", func(s *api.Session) { s.AgentType = "implementer" }),
		updateChange("archive", func(s *api.Session) { s.ArchivedAt = &archivedAt }),
	}
	for _, first := range changes {
		for _, second := range changes {
			if first.name == second.name {
				continue
			}
			t.Run(first.name+" before "+second.name, func(t *testing.T) {
				ctx := t.Context()
				database := testdbfixture.Open(t, "sessions.db")
				testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
				sessions := NewSQL(database).Sessions
				created, err := sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create chat", err)
				want, err := sessions.Get(ctx, created.ID)
				testutil.FailErr(t, "read created chat", err)
				first.want(want)
				second.want(want)

				contended := NewSQL(&competingCommit{ReadHandle: database, commit: func() {
					testutil.FailErr(t, "commit "+first.name, first.write(ctx, sessions, created.ID))
				}}).Sessions
				testutil.FailErr(t, "commit "+second.name, second.write(ctx, contended, created.ID))

				got, err := sessions.Get(ctx, created.ID)
				testutil.FailErr(t, "read chat", err)
				want.UpdatedAt = got.UpdatedAt
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("chat = %+v, want %+v", got, want)
				}
			})
		}
	}
}
