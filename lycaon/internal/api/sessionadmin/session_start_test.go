package sessionadmin_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	rejectTaskStarts = `CREATE TRIGGER reject_task_start BEFORE INSERT ON source_checkpoints WHEN NEW.kind = 'session' BEGIN SELECT RAISE(ABORT, 'boundary rejected'); END`
	countChats       = `SELECT (SELECT COUNT(*) FROM sessions), (SELECT COUNT(DISTINCT session_id) FROM source_checkpoints WHERE kind = 'session')`
)

// A chat and the boundary its work is reviewed against are stored together, by
// every way a person starts one.
func TestChatExistsOnlyWithItsTaskStart(t *testing.T) {
	for _, way := range []string{"create", "materialize"} {
		t.Run(way, func(t *testing.T) {
			_, database, withLedger := contractfixture.TestSourceLedger(t)
			server := contractfixture.NewTestServer(t, withLedger)
			project := contractfixture.CreateProjectForTest(t, server, t.TempDir())
			start := func() bool {
				if way == "materialize" {
					_, err := server.Admin.SessionAdmin.Lifecycle.MaterializeSession(t.Context(), wire.CreateSessionRequest{ProjectID: project.ID, Posture: wire.SessionPostureBuild})
					return err == nil
				}
				w := httptest.NewRecorder()
				body := fmt.Sprintf(`{"project_id":%q,"posture":"build"}`, project.ID)
				server.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/sessions", strings.NewReader(body)))
				contractfixture.DrainBackground(t, server)
				return w.Code == http.StatusAccepted
			}
			stored := func() (chats, starts int) {
				testutil.FailErr(t, "count chats", database.QueryRowContext(t.Context(), countChats).Scan(&chats, &starts))
				return chats, starts
			}
			if !start() {
				t.Fatal("chat was refused")
			}
			if chats, starts := stored(); chats != 1 || starts != 1 {
				t.Fatalf("stored %d chats with %d task starts, want one of each", chats, starts)
			}
			_, err := database.ExecContext(t.Context(), rejectTaskStarts)
			testutil.FailErr(t, "reject task starts", err)
			if start() {
				t.Fatal("chat was created without its task start")
			}
			if chats, _ := stored(); chats != 1 {
				t.Fatalf("a refused chat was stored: %d chats", chats)
			}
		})
	}
}

// unreadableChat fails every read of one chat.
type unreadableChat struct {
	store.SessionRepository
	id string
}

func (s unreadableChat) Get(ctx context.Context, id string) (*wire.Session, error) {
	if id == s.id {
		return nil, errUnreadable
	}
	return s.SessionRepository.Get(ctx, id)
}

// Recovery settles every interrupted chat. One that cannot be read ends as
// failed wherever it comes in the list, and the others become ready with the
// boundary their work is reviewed against.
func TestResumePreparingSessionsSettlesEveryChat(t *testing.T) {
	const chats = 3
	for failing := range chats {
		t.Run(fmt.Sprintf("chat %d unreadable", failing), func(t *testing.T) {
			_, database, withLedger := contractfixture.TestSourceLedger(t)
			server := contractfixture.NewTestServer(t, withLedger)
			project := contractfixture.CreateProjectForTest(t, server, t.TempDir())
			lifecycle := server.Admin.SessionAdmin.Lifecycle
			sessions := lifecycle.SessionStore
			for range chats {
				_, err := sessions.CreateWithStatus(t.Context(), wire.CreateSessionRequest{ProjectID: project.ID, Posture: wire.SessionPostureSpec}, project.ID, wire.SessionStatusPreparing)
				testutil.FailErr(t, "create interrupted chat", err)
			}
			ids, err := sessions.ListPreparingSessionIDs(t.Context())
			testutil.FailErr(t, "list interrupted chats", err)
			if len(ids) != chats {
				t.Fatalf("interrupted chats = %v", ids)
			}
			lifecycle.SessionStore = unreadableChat{SessionRepository: sessions, id: ids[failing]}
			testutil.FailErr(t, "resume chats", lifecycle.ResumePreparingSessions(t.Context()))
			contractfixture.DrainBackground(t, server)
			for i, id := range ids {
				want, wantStarts := wire.SessionStatusIdle, 1
				if i == failing {
					want, wantStarts = wire.SessionStatusError, 0
				}
				var starts int
				testutil.FailErr(t, "count task starts", database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM source_checkpoints WHERE kind = 'session' AND session_id = ?`, id).Scan(&starts))
				if starts != wantStarts {
					t.Errorf("chat %d has %d task starts, want %d", i, starts, wantStarts)
				}
				sess, err := sessions.Get(t.Context(), id)
				testutil.FailErr(t, "read resumed chat", err)
				if sess.Status != want {
					t.Errorf("chat %d status = %s, want %s", i, sess.Status, want)
				}
			}
		})
	}
}
