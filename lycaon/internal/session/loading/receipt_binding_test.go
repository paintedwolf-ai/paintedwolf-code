package loading

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type decisionReceiptStore struct {
	Sessions
	Compaction
	Turns
	receipts []store.TurnLoadReceipt
}

func (*decisionReceiptStore) Get(context.Context, string) (*api.Session, error) {
	return &api.Session{ID: "session"}, nil
}
func (s *decisionReceiptStore) PutTurnLoadReceipt(_ context.Context, r store.TurnLoadReceipt) (store.TurnLoadReceipt, error) {
	r.ID = int64(len(s.receipts) + 1)
	s.receipts = append(s.receipts, r)
	return r, nil
}
func (s *decisionReceiptStore) LatestTurnLoadReceipt(context.Context, string) (store.TurnLoadReceipt, bool, error) {
	if len(s.receipts) == 0 {
		return store.TurnLoadReceipt{}, false, nil
	}
	return s.receipts[len(s.receipts)-1], true, nil
}

func (s *decisionReceiptStore) ListTurnLoadReceiptsForTurns(_ context.Context, openings []string) ([]store.TurnLoadReceipt, error) {
	var out []store.TurnLoadReceipt
	for _, r := range s.receipts {
		if slices.Contains(openings, r.OpeningMessageID) {
			out = append(out, r)
		}
	}
	return out, nil
}
func (s *decisionReceiptStore) HasTurnDecision(_ context.Context, sessionID string) (bool, error) {
	return slices.ContainsFunc(s.receipts, func(r store.TurnLoadReceipt) bool {
		return r.SessionID == sessionID && r.Trigger == store.TurnLoadTriggerTurn
	}), nil
}

func TestLatestDecisionIsTheSessionsNewestReceipt(t *testing.T) {
	if _, found, err := (*Service)(nil).LatestDecision(t.Context(), "session"); found || err != nil {
		t.Fatalf("unconfigured service found a decision: %v", err)
	}
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	sessA, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session A", err)
	sessB, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session B", err)
	sessEmpty, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create empty session", err)

	s := &Service{sessionStore: repos.Sessions, compactionStore: repos.Compaction, turnStore: repos.Turns, Ledger: turnload.NewLedger()}
	if _, found, err := s.LatestDecision(t.Context(), sessA.ID); err != nil || found {
		t.Fatalf("a decision was found before any was recorded: found=%v err=%v", found, err)
	}
	// Interleave receipts across sessions with another session holding the newest global ID.
	for _, rec := range []store.TurnLoadReceipt{
		{SessionID: sessA.ID, Engine: "first"},
		{SessionID: sessB.ID, Engine: "other-mid"},
		{SessionID: sessA.ID, Engine: "second"},
		{SessionID: sessB.ID, Engine: "other-newest"},
	} {
		rec.Trigger = store.TurnLoadTriggerTurn
		_, err := repos.Turns.PutTurnLoadReceipt(t.Context(), rec)
		testutil.FailErr(t, "record decision "+rec.Engine, err)
	}
	latest, found, err := s.LatestDecision(t.Context(), sessA.ID)
	testutil.FailErr(t, "read latest decision for session A", err)
	if !found || latest.SessionID != sessA.ID || latest.Engine != "second" {
		t.Fatalf("latest for session A = %+v (found=%v), want session A engine=second", latest, found)
	}
	if _, found, err := s.LatestDecision(t.Context(), sessEmpty.ID); err != nil || found {
		t.Fatalf("empty session unexpectedly returned receipt: found=%v err=%v", found, err)
	}
}

func TestRequestAndSkillLookupReceiptsRetainCallAndStandingSurface(t *testing.T) {
	repository := &decisionReceiptStore{}
	s := &Service{sessionStore: repository, compactionStore: repository, turnStore: repository, Ledger: turnload.NewLedger()}
	s.Ledger.BeginTurn("session", turnload.TurnOpening{OpeningMessageID: "opening", Request: "Inspect repository", Loadable: []string{"read"}}, turnload.Decision{})
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session", ToolCallID: "call", Agent: "implementer"}, Turn: tools.InvocationTurn{TurnSurfaceID: "implement"}}
	outcome := s.ResolveToolRequest(t.Context(), tctx, "read", []turnload.ToolCard{{Name: "read"}})
	s.RecordToolRequest(t.Context(), tctx, outcome, turnload.RequestToolsResult{Loaded: []string{"read"}}, time.Millisecond)
	s.LookupSkills(t.Context(), tctx, "Review Go code", []skills.Skill{{Name: "review"}})
	if len(repository.receipts) != 2 {
		t.Fatalf("receipts=%+v", repository.receipts)
	}
	for _, receipt := range repository.receipts {
		if receipt.SessionID != "session" || receipt.ToolCallID != "call" || receipt.OpeningMessageID != "opening" || receipt.SurfaceID != "implement" || receipt.Standing == "" {
			t.Fatalf("receipt association=%+v", receipt)
		}
	}
	if repository.receipts[0].Trigger != store.TurnLoadTriggerRequest || !strings.Contains(repository.receipts[0].Decisions, `"loaded":["read"]`) || repository.receipts[1].Trigger != store.TurnLoadTriggerLookup {
		t.Fatalf("receipts=%+v", repository.receipts)
	}
}

func TestContinuationVisibilityRecordsOnlyChangedSurfaces(t *testing.T) {
	repository := &decisionReceiptStore{}
	service := &Service{sessionStore: repository, compactionStore: repository, turnStore: repository, Ledger: turnload.NewLedger()}
	sess := &api.Session{ID: "session"}
	service.Ledger.Restore(sess.ID, turnload.Standing{}, nil)
	service.reconcileVisibility(t.Context(), sess, "opening", "implement", turnload.Surface{Immediate: []string{"command"}, Loadable: []string{"task", "search"}}, turnload.RankingUnavailable)
	service.reconcileVisibility(t.Context(), sess, "opening", "implement", turnload.Surface{Immediate: []string{"command"}, Loadable: []string{"task", "search"}}, turnload.RankingUnavailable)
	if len(repository.receipts) != 1 {
		t.Fatalf("unchanged continuation duplicated receipts: %+v", repository.receipts)
	}
	receipt := repository.receipts[0]
	if receipt.Trigger != store.TurnLoadTriggerVisibility || receipt.OpeningMessageID != "opening" || !receipt.Abstained || strings.Contains(receipt.Decisions, `"turn"`) {
		t.Fatalf("visibility claimed a turn decision: %+v", receipt)
	}
	var standing turnload.Standing
	testutil.FailErr(t, "decode visibility", json.Unmarshal([]byte(receipt.Standing), &standing))
	restored := turnload.NewLedger()
	restored.Restore(sess.ID, standing, nil)
	if !restored.FullCatalog(sess.ID) || len(restored.Standing(sess.ID).Tools) != 2 || len(restored.Active(sess.ID)) != 0 || len(restored.Needed(sess.ID)) != 0 {
		t.Fatalf("restored visibility before reconciliation = %+v active=%v", restored.Standing(sess.ID), restored.Active(sess.ID))
	}
	restored.ReconcileCatalog(sess.ID, "opening", turnload.Surface{Immediate: []string{"command"}, Loadable: []string{"task", "search"}}, "")
	if len(restored.Active(sess.ID)) != 2 {
		t.Fatalf("restored active after reconciliation = %v", restored.Active(sess.ID))
	}
	service.reconcileVisibility(t.Context(), sess, "opening", "implement", turnload.Surface{Immediate: []string{"command"}, Loadable: []string{"task"}}, "")
	if len(repository.receipts) != 2 || service.Ledger.Active(sess.ID)["search"] {
		t.Fatal("scope restriction was not recorded")
	}
}
