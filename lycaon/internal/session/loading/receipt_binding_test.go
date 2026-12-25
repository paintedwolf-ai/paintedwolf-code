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
	"github.com/lycaon/lycaon/internal/skills"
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
	repository := &decisionReceiptStore{}
	s := &Service{sessionStore: repository, compactionStore: repository, turnStore: repository, Ledger: turnload.NewLedger()}
	if _, found, _ := s.LatestDecision(t.Context(), "session"); found {
		t.Fatal("a decision was found before any was recorded")
	}
	for _, engine := range []string{"first", "second"} {
		_, err := repository.PutTurnLoadReceipt(t.Context(), store.TurnLoadReceipt{SessionID: "session", Engine: engine})
		testutil.FailErr(t, "record decision", err)
	}
	latest, found, err := s.LatestDecision(t.Context(), "session")
	testutil.FailErr(t, "read latest decision", err)
	if !found || latest.ID != 2 || latest.Engine != "second" {
		t.Fatalf("latest = %+v", latest)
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
