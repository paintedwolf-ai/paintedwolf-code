package session

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestAgentNotePairSSEAndHydration(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "note-pair.db")

	sqlStore := store.NewSQL(sqlDB)
	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	mgr := NewHost(sqlStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetEventPublisher(pub)

	ctx := context.Background()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	sess, err := sqlStore.Sessions.Create(ctx, wire.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	ch, unsub, err := hub.Subscribe(ctx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	t.Cleanup(unsub)

	toolID := uuid.NewString()
	noteID := uuid.NewString()
	toolMsg := wire.Message{
		ID:         toolID,
		Role:       wire.MessageRoleTool,
		Content:    `{"status":"noted","message_id":"` + noteID + `"}`,
		Visibility: wire.MessageVisibilityTranscript,
		CreatedAt:  time.Now().UTC(),
		ToolResult: &wire.ToolResult{
			ToolCallID: "call_note",
			Tool:       "surface_note",
			Content:    `{"status":"noted"}`,
			Outcome:    wire.ToolResultOutcomeCompleted,
		},
	}
	noteMsg := wire.Message{
		ID:         noteID,
		Role:       wire.MessageRoleAssistant,
		Kind:       wire.MessageKindAgentNote,
		Content:    "Auth lives in middleware.go.",
		Visibility: wire.MessageVisibilityTranscript,
		CreatedAt:  time.Now().UTC().Add(time.Millisecond),
		Grounding:  &wire.CitationGrounding{Traced: true},
	}

	testutil.FailErr(t, "append pair", mgr.Runner.Transcript.Append(ctx, sess.ID, toolMsg, noteMsg))

	toolEv := waitParentMessageAppend(t, ch, sess.ID, toolID)
	noteEv := waitParentMessageAppend(t, ch, sess.ID, noteID)
	if toolEv.Message.Ord <= 0 || noteEv.Message.Ord <= 0 {
		t.Fatalf("SSE ords tool=%d note=%d", toolEv.Message.Ord, noteEv.Message.Ord)
	}
	if noteEv.Message.Ord != toolEv.Message.Ord+1 {
		t.Fatalf("SSE ord gap: tool=%d note=%d want contiguous", toolEv.Message.Ord, noteEv.Message.Ord)
	}
	if noteEv.Message.Kind != wire.MessageKindAgentNote {
		t.Fatalf("SSE kind = %q", noteEv.Message.Kind)
	}

	hydrated, err := sqlStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
	var toolRow, noteRow *wire.Message
	for i := range hydrated {
		switch hydrated[i].ID {
		case toolID:
			toolRow = &hydrated[i]
		case noteID:
			noteRow = &hydrated[i]
		}
	}
	if toolRow == nil || noteRow == nil {
		t.Fatalf("hydration missing rows tool=%v note=%v len=%d", toolRow != nil, noteRow != nil, len(hydrated))
	}
	if noteRow.Ord != toolRow.Ord+1 {
		t.Fatalf("hydrate ord gap: tool=%d note=%d", toolRow.Ord, noteRow.Ord)
	}
	if noteRow.Kind != wire.MessageKindAgentNote {
		t.Fatalf("hydrate kind = %q", noteRow.Kind)
	}
	if noteRow.Grounding == nil || !noteRow.Grounding.Traced {
		t.Fatalf("hydrate grounding = %+v", noteRow.Grounding)
	}
}

// Stored mid-turn notes stay verbatim across pagination and reopen, whether
// earlier sessions stored bare pathless handles or plain prose, while keeping
// their cited_evidence contract intact.
func TestHistoricalNotesPreserveStoredContentAcrossPaginationAndReopen(t *testing.T) {
	const excerpt = "original command receipt"
	cases := []struct {
		name          string
		storedContent string
	}{
		{name: "without pathless handle (plain prose)", storedContent: "As reported by."},
		{name: "with pathless handle (earlier session)", storedContent: "As reported by command#23."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testdbfixture.Open(t, "pathless-note.db")
			repos := store.NewSQL(db)
			mgr := NewHost(repos, Models{Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
			ctx := t.Context()
			testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, t.TempDir())
			sess, err := repos.Sessions.Create(ctx, wire.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			carrier := wire.Message{
				ID:        uuid.NewString(),
				Role:      wire.MessageRoleAssistant,
				Content:   "As reported by [command#23].",
				ToolCalls: []wire.ToolCall{{ID: "call", Name: "read"}},
			}
			note := wire.Message{
				ID:      wire.MidTurnNoteID(carrier.ID),
				Role:    wire.MessageRoleAssistant,
				Kind:    wire.MessageKindAgentNote,
				Content: tc.storedContent,
				Grounding: &wire.CitationGrounding{
					Traced: true,
					CitedEvidence: []wire.CitationGroundingCitedEvidence{{
						Handle:  "command#23",
						Verdict: wire.CitationVerdictTraced,
						Excerpt: excerpt,
					}},
				},
			}
			testutil.FailErr(t, "store note and carrier", mgr.Runner.Transcript.Append(ctx, sess.ID, note, carrier))

			after := int64(0)
			for _, limit := range []int{1, 10} {
				page, err := mgr.Runner.Transcript.GetTranscriptPage(ctx, sess.ID, wire.TranscriptPageQuery{After: &after, Limit: limit})
				testutil.FailErr(t, "reopen transcript page", err)
				if len(page.Messages) == 0 || page.Messages[0].ID != note.ID {
					t.Fatalf("limit=%d reopened messages = %+v", limit, page.Messages)
				}
				got := page.Messages[0]
				if got.Content != tc.storedContent {
					t.Fatalf("limit=%d content = %q, want %q", limit, got.Content, tc.storedContent)
				}
				if got.Grounding == nil || !got.Grounding.Traced || len(got.Grounding.CitedEvidence) != 1 ||
					got.Grounding.CitedEvidence[0].Handle != "command#23" ||
					got.Grounding.CitedEvidence[0].Verdict != wire.CitationVerdictTraced ||
					got.Grounding.CitedEvidence[0].Excerpt != excerpt {
					t.Fatalf("limit=%d grounding = %+v", limit, got.Grounding)
				}
			}
		})
	}
}
