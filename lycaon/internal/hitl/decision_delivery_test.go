package hitl_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hitl"
	llmtranscript "github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/persondecisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// decisionCall is one command call that asks a person for several decisions.
type decisionCall struct {
	db        db.ReadHandle
	ctx       context.Context
	mgr       *hitl.Checkpoints
	repos     *sessionstore.Repositories
	sessionID string
	decided   []string
	sent      map[string][32]byte
}

func newDecisionCall(t *testing.T) *decisionCall {
	t.Helper()
	sqlDB, mgr, sessionID := newTestManager(t)
	insertSession(t, sqlDB, sessionID)
	mgr.Authority.SetApprovalAuthorityInstaller(noopApprovalInstaller{})
	return &decisionCall{
		db:  sqlDB,
		ctx: testdbseed.OwnerCaller(t, t.Context(), sqlDB), mgr: mgr,
		repos: sessionstore.NewSQL(sqlDB), sessionID: sessionID, sent: map[string][32]byte{},
	}
}

func (c *decisionCall) add(t *testing.T, messages ...api.Message) {
	t.Helper()
	testutil.FailErr(t, "add messages", c.repos.Transcript.AppendMessages(c.ctx, c.sessionID, messages...))
}

func (c *decisionCall) recordResult(t *testing.T) {
	t.Helper()
	c.add(t, api.Message{
		ID: "result", Role: api.MessageRoleTool, Content: "started",
		ToolResult: &api.ToolResult{ToolCallID: "call", Tool: "command", Content: "started"},
	})
}

// decide asks about one more command of the call; every second one is denied.
func (c *decisionCall) decide(t *testing.T) {
	t.Helper()
	command := fmt.Sprintf("git status %d", len(c.decided))
	resp, err := requestExplicitApprovalCheckpoint(t, c.ctx, c.mgr, hitl.CheckpointRequest{
		SessionID: c.sessionID, Kind: api.CheckpointKindToolApproval, ToolCallID: "call",
		ProposedAction: &hitl.ProposedAction{
			Invocation:   hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": command}},
			Presentation: hitl.ActionPresentation{Command: command},
		},
	})
	testutil.FailErr(t, "request checkpoint", err)
	if len(c.decided)%2 == 0 {
		_, err = c.mgr.Authority.ResolveApprovalOption(c.ctx, c.sessionID, resp.CheckpointID, "approve_current_action")
	} else {
		_, err = c.mgr.ResolveCheckpoint(c.ctx, c.sessionID, resp.CheckpointID, api.CheckpointKindToolApproval, &hitl.DecisionResult{Comments: "Use the other folder."}, nil)
	}
	testutil.FailErr(t, "decide", err)
	c.decided = append(c.decided, resp.CheckpointID)
}

// request starts a model request on a new host: it loads the chat, takes the
// waiting decisions and sends both. It fails if a row that an earlier request
// carried is no longer what it was.
func (c *decisionCall) request(t *testing.T) []api.Message {
	t.Helper()
	carried := c.chat(t)
	taken, err := persondecisions.New(c.repos.Transcript, appendTo{c.repos.Transcript}).Take(c.ctx, c.sessionID)
	testutil.FailErr(t, "take decisions", err)
	carried = append(carried, taken...)
	for _, message := range carried {
		digest, err := history.CanonicalRowDigest(message)
		testutil.FailErr(t, "digest row", err)
		if before, ok := c.sent[message.ID]; ok && before != digest {
			t.Fatalf("sent row %s changed: %+v", message.ID, message)
		}
		c.sent[message.ID] = digest
	}
	if stored := c.chat(t); !slices.EqualFunc(carried, stored, func(a, b api.Message) bool { return a.ID == b.ID }) {
		t.Fatalf("request carries %d rows, the chat holds %d", len(carried), len(stored))
	}
	return carried
}

func (c *decisionCall) rewind(t *testing.T, anchor string) {
	t.Helper()
	storetest.Rewind(t, c.repos.Rewind, c.sessionID, anchor)
	kept := map[string]bool{}
	for _, message := range c.chat(t) {
		kept[message.ID] = true
	}
	for id := range c.sent {
		if !kept[id] {
			delete(c.sent, id)
		}
	}
}

func (c *decisionCall) chat(t *testing.T) []api.Message {
	t.Helper()
	messages, err := c.repos.Transcript.GetMessages(c.ctx, c.sessionID)
	testutil.FailErr(t, "read chat", err)
	return messages
}

type appendTo struct {
	sessionstore.TranscriptRepository
}

func (a appendTo) Append(ctx context.Context, sessionID string, messages ...api.Message) error {
	return a.AppendMessages(ctx, sessionID, messages...)
}

// Every decision on a call reaches the model once and in order, wherever the
// call's result and the requests fall between them, and no row that a request
// carried changes.
func TestEveryDecisionOnACallReachesTheModelOnceInOrder(t *testing.T) {
	steps := map[byte]func(*decisionCall, *testing.T){
		'd': (*decisionCall).decide, 'r': (*decisionCall).recordResult,
		'q': func(c *decisionCall, t *testing.T) { t.Helper(); c.request(t) },
	}
	var sequences []string
	for decisions := 1; decisions <= 3; decisions++ {
		for before := 0; before <= decisions; before++ {
			late := []string{strings.Repeat("d", before) + "rq"}
			for range decisions - before {
				var longer []string
				for _, sequence := range late {
					longer = append(longer, sequence+"d", sequence+"dq")
				}
				late = longer
			}
			sequences = append(sequences, late...)
		}
	}
	for _, sequence := range sequences {
		t.Run(sequence, func(t *testing.T) {
			call := newDecisionCall(t)
			for i := range len(sequence) {
				steps[sequence[i]](call, t)
			}
			call.request(t)
			read := llmtranscript.Project(call.request(t))
			var order []string
			for _, message := range read {
				for _, id := range call.decided {
					if strings.Contains(message.Content, id) {
						order = append(order, id)
					}
				}
			}
			if !slices.Equal(order, call.decided) {
				t.Fatalf("the model reads decisions %v, want %v", order, call.decided)
			}
			result, err := call.repos.Transcript.GetMessage(call.ctx, call.sessionID, "result")
			testutil.FailErr(t, "read result", err)
			if shown := result.ToolResult.CheckpointDecision; shown == nil || shown.CheckpointID != call.decided[len(call.decided)-1] {
				t.Fatalf("people see %+v, want the newest decision", shown)
			}
		})
	}
}

// The model reads the decision on a call for as long as the chat holds the
// call, also when a rewind removed the message that had taken it there.
func TestDecisionLastsAsLongAsItsCall(t *testing.T) {
	for _, removed := range []bool{true, false} {
		for _, delivered := range []bool{true, false} {
			t.Run(fmt.Sprintf("call removed=%t/delivered=%t", removed, delivered), func(t *testing.T) {
				call := newDecisionCall(t)
				call.add(t, api.Message{ID: "go", Role: api.MessageRoleUser, Content: "go"})
				call.recordResult(t)
				call.add(t, api.Message{ID: "later", Role: api.MessageRoleUser, Content: "later"})
				call.decide(t)
				if delivered {
					call.request(t)
				}
				anchor := "later"
				if removed {
					anchor = "result"
				}
				call.rewind(t, anchor)
				reads := false
				for _, message := range llmtranscript.Project(call.request(t)) {
					reads = reads || strings.Contains(message.Content, call.decided[0])
				}
				if reads == removed {
					t.Fatalf("the model reads the decision = %t", reads)
				}
			})
		}
	}
}

func TestRescreenPreservesDecisionsMadeAfterTheRead(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprintf("decision at recording=%t", early), func(t *testing.T) {
			call := newDecisionCall(t)
			if early {
				call.decide(t)
			}
			call.recordResult(t)
			call.decide(t)
			stale, err := call.repos.Transcript.GetMessage(call.ctx, call.sessionID, "result")
			testutil.FailErr(t, "read for screening", err)
			call.decide(t)
			var count int
			var indexed string
			err = call.db.QueryRowContext(call.ctx, `SELECT count(*), coalesce(max(id), '') FROM evidence_index
				WHERE session_id = ? AND message_id = ? AND kind = 'checkpoint_decision'`, call.sessionID, stale.ID).Scan(&count, &indexed)
			testutil.FailErr(t, "read decision index before rescreen", err)
			if count != 1 || indexed != search.RowID(search.SourceMessage, stale.ID, "checkpoint:"+call.decided[len(call.decided)-1]) {
				t.Errorf("search has %d decisions, latest indexed as %q", count, indexed)
			}
			stale.Content = "screened"
			updated, _, err := call.repos.Transcript.RescreenMessage(call.ctx, call.sessionID, stale.ID, storetest.With(stale))
			testutil.FailErr(t, "replace screened row", err)
			stored, err := call.repos.Transcript.GetMessage(call.ctx, call.sessionID, stale.ID)
			testutil.FailErr(t, "reload screened row", err)
			for _, row := range []api.Message{updated, stored} {
				latest := row.ToolResult.CheckpointDecision
				if row.Content != stale.Content || latest == nil || latest.CheckpointID != call.decided[len(call.decided)-1] {
					t.Fatalf("screened row lost the latest decision or content: %+v", row)
				}
				recorded := row.ToolResult.AsModelReads().CheckpointDecision
				if early && (recorded == nil || recorded.CheckpointID != call.decided[0]) || !early && recorded != nil {
					t.Fatalf("model received a changed decision: %+v", recorded)
				}
			}
		})
	}
}
