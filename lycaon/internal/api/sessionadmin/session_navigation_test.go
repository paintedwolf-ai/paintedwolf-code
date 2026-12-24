package sessionadmin

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/session/store"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type lifetimeSessions struct {
	requestscope.Sessions
	seen context.Context
}

func (s *lifetimeSessions) Get(ctx context.Context, _ string) (*wire.Session, error) {
	s.seen = ctx
	return nil, store.ErrSessionNotFound
}

// Opening a link may read a large file on a slow volume, so only the request
// ends the work.
func TestMessageNavigationLivesAsLongAsItsRequest(t *testing.T) {
	sessions := &lifetimeSessions{}
	nav := &Navigation{SessionStore: sessions, responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}}
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	body := `{"message_id":"m","content_sha256":"` + strings.Repeat("0", 64) + `"}`
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/sessions/chat/navigation", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	nav.HandleResolveMessageNavigation(httptest.NewRecorder(), req)
	if sessions.seen == nil {
		t.Fatal("the request did not reach the chat")
	}
	if deadline, ok := sessions.seen.Deadline(); ok {
		t.Errorf("work must end by %s although its request has no deadline", deadline)
	}
	leave()
	if sessions.seen.Err() == nil {
		t.Error("work outlives the request that asked for it")
	}
}
