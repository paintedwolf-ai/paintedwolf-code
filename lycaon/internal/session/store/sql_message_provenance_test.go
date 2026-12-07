package store

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMessageProvenanceRoundTrips(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	store := NewSQL(sqlDB)
	sess, err := store.Sessions.Create(context.Background(), api.CreateSessionRequest{
		Posture: api.SessionPostureBuild, ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	want := api.Message{
		ID: "mixed", Role: api.MessageRoleUser, Content: "inspect\nfile",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
		ContentParts: []api.MessageContentPart{
			{Content: "inspect", Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted},
			{Content: "file", Origin: api.MessageOriginAttachment, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Source: "attachment", MediaType: "text/plain"},
		},
	}
	testutil.FailErr(t, "append", store.Transcript.AppendMessages(context.Background(), sess.ID, want))
	got, err := store.Transcript.GetMessages(context.Background(), sess.ID)
	testutil.FailErr(t, "get messages", err)
	if len(got) != 1 || got[0].Origin != want.Origin || got[0].Authority != want.Authority ||
		got[0].TrustTier != want.TrustTier || len(got[0].ContentParts) != 2 {
		t.Fatalf("round trip = %+v", got)
	}
	part := got[0].ContentParts[1]
	if part.Origin != api.MessageOriginAttachment || part.Authority != api.ContentAuthorityNone ||
		part.TrustTier != api.ContentTrustTierUntrusted ||
		part.Source != "attachment" || part.MediaType != "text/plain" {
		t.Fatalf("part = %+v", part)
	}
}

func TestMessageOriginsBatchLookup(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild, ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	other, err := st.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild, ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create other session", err)

	testutil.FailErr(t, "append session messages", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "asst-model", Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel, Content: "hi"},
		api.Message{ID: "asst-host", Role: api.MessageRoleAssistant, Origin: api.MessageOriginHost, Content: ""},
	))
	testutil.FailErr(t, "append other session message", st.Transcript.AppendMessages(ctx, other.ID,
		api.Message{ID: "other-host", Role: api.MessageRoleAssistant, Origin: api.MessageOriginHost, Content: ""},
	))

	// Empty slice returns nil, nil.
	if got, err := st.Transcript.MessageOrigins(ctx, sess.ID, nil); err != nil || got != nil {
		t.Fatalf("empty ids = (%v, %v), want (nil, nil)", got, err)
	}

	// Non-matching IDs (including another session's ID) return nil, nil.
	if got, err := st.Transcript.MessageOrigins(ctx, sess.ID, []string{"missing", "other-host"}); err != nil || got != nil {
		t.Fatalf("missing ids = (%v, %v), want (nil, nil)", got, err)
	}

	// Matching IDs return their stored origins, ignoring unknown or cross-session IDs.
	got, err := st.Transcript.MessageOrigins(ctx, sess.ID, []string{"asst-model", "asst-host", "missing", "other-host"})
	testutil.FailErr(t, "lookup origins", err)
	if len(got) != 2 || got["asst-model"] != api.MessageOriginModel || got["asst-host"] != api.MessageOriginHost {
		t.Fatalf("origins = %v, want asst-model=model, asst-host=host", got)
	}

	// Canceled context surfaces query error.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.Transcript.MessageOrigins(canceledCtx, sess.ID, []string{"asst-model"}); err == nil {
		t.Fatal("expected error for canceled context")
	}
}
