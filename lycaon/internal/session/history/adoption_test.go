package history

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every path that writes a compaction generation records why, and the facts
// recorded with the reason satisfy it.
func TestEveryAdoptionPathRecordsItsReason(t *testing.T) {
	chunkConfig := func() compaction.CompactionConfig {
		cfg := compaction.DefaultCompactionConfig()
		cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 131072, TargetPct: 1})
		cfg.KeepRecentMessages = 1
		cfg.ChunkTokenThreshold = 300
		cfg.ChunkMinSavingsTokens = 100
		cfg.ChunkTargetTokens = 50
		cfg.ChunkStrategyDefault = "truncate"
		return cfg
	}
	paths := []struct {
		name  string
		adopt func(t *testing.T) (*Service, string)
		want  AdoptionReason
	}{
		{"manual", func(t *testing.T) (*Service, string) {
			mgr, st := newCompactionManager(t, chunkConfig())
			sess := seededSession(t, st, api.Message{ID: "old", Role: api.MessageRoleAssistant, Content: strings.Repeat("Earlier observations.\n", 3000)},
				api.Message{ID: "request", Role: api.MessageRoleUser, Content: "Continue."})
			_, err := mgr.ForceCompact(t.Context(), sess.ID)
			testutil.FailErr(t, "force compact", err)
			return mgr, sess.ID
		}, AdoptionManual},
		{"background", func(t *testing.T) (*Service, string) {
			mgr, st := newCompactionManager(t, chunkConfig())
			sess := seededSession(t, st, api.Message{ID: "old", Role: api.MessageRoleAssistant, Content: strings.Repeat("Earlier observations.\n", 3000)},
				api.Message{ID: "request", Role: api.MessageRoleUser, Content: "Continue."})
			mgr.runBackgroundCompactionPage(t.Context(), sess.ID, mgr.Compactor.(*compaction.SimpleCompactor))
			return mgr, sess.ID
		}, ""},
		{"background_rows", func(t *testing.T) (*Service, string) {
			guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
			svc, st, sess := newTurnSession(t, boundaryTestConfig(t))
			rows := []api.Message{{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Implement feature"}}
			for i := range 140 {
				rows = append(rows, turnExchange(i, boundaryBody)...)
			}
			seedBoundaryRows(t, st, sess.ID, rows)
			svc.runBackgroundCompactionPage(t.Context(), sess.ID, svc.Compactor.(*compaction.SimpleCompactor))
			return svc, sess.ID
		}, ""},
		{"synthesis", func(t *testing.T) (*Service, string) {
			mgr, st := newCompactionManager(t, chunkConfig())
			sess := seededSession(t, st, api.Message{ID: "source", Role: api.MessageRoleAssistant, Content: strings.Repeat("original observation ", 100)})
			rows, err := st.Transcript.GetMessages(t.Context(), sess.ID)
			testutil.FailErr(t, "read source", err)
			snapshot := store.CompactionView{CoveredThroughOrd: rows[0].Ord, CoveredThroughID: rows[0].ID, SourceSeq: rows[0].Seq}
			report := compaction.CompactionReport{SessionCompacted: true, TokensBefore: 1000, TokensAfter: 20,
				Continuation: &messageview.Continuation{Format: messageview.ContinuationFormat, ThroughOrd: rows[0].Ord}}
			published, err := mgr.publishReductionSynthesis(t.Context(), compaction.SessionInfo{ID: sess.ID}, rows, snapshot,
				[]compaction.ContextMessage{{ID: "summary", Role: "assistant", Content: "A concise observation."}}, report)
			testutil.FailErr(t, "publish synthesis", err)
			if !published {
				t.Fatal("synthesis was not published")
			}
			return mgr, sess.ID
		}, AdoptionSynthesis},
	}
	for _, path := range paths {
		t.Run(path.name, func(t *testing.T) {
			svc, sessionID := path.adopt(t)
			current, err := svc.sessionStore.Get(t.Context(), sessionID)
			testutil.FailErr(t, "read generation", err)
			adoptions := svc.Adoptions(sessionID)
			if current.CompactionGeneration == 0 || len(adoptions) != current.CompactionGeneration {
				t.Fatalf("generation %d has %d recorded adoptions", current.CompactionGeneration, len(adoptions))
			}
			for i, a := range adoptions {
				if a.Generation != i+1 {
					t.Fatalf("adoption %d records generation %d", i, a.Generation)
				}
				assertAdoptionHolds(t, a)
			}
			if path.want != "" && adoptions[len(adoptions)-1].Reason != path.want {
				t.Fatalf("reason = %q, want %q", adoptions[len(adoptions)-1].Reason, path.want)
			}
		})
	}
}

func TestGenerationWithoutReasonIsNotWritten(t *testing.T) {
	mgr, st := newCompactionManager(t, compaction.DefaultCompactionConfig())
	sess := seededSession(t, st, api.Message{ID: "source", Role: api.MessageRoleAssistant, Content: "observation"})
	rows, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read source", err)
	err = mgr.writeCompactionView(t.Context(), sess, rows, compaction.ContextMessagesFromAPI(rows), compaction.CompactionReport{}, Adoption{}, rows[0].Ord, rows[0].ID, rows[0].Seq)
	if !errors.Is(err, errAdoptionReasonMissing) {
		t.Fatalf("write without reason returned %v", err)
	}
	current, err := st.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "read generation", err)
	if current.CompactionGeneration != 0 || len(mgr.Adoptions(sess.ID)) != 0 {
		t.Fatalf("generation %d, adoptions %v", current.CompactionGeneration, mgr.Adoptions(sess.ID))
	}
}

func assertAdoptionHolds(t *testing.T, a Adoption) {
	t.Helper()
	switch a.Reason {
	case AdoptionBudget:
		if a.TriggerTokens <= 0 || a.BudgetTokens < a.TriggerTokens {
			t.Fatalf("budget adoption below its trigger: %+v", a)
		}
	case AdoptionRowPressure:
		if !a.MorePages && a.Rows <= a.MaxRows {
			t.Fatalf("row-pressure adoption within its row bound: %+v", a)
		}
	case AdoptionOversizedChunk:
		if a.ChunksCompacted == 0 {
			t.Fatalf("oversized-chunk adoption compacted no chunk: %+v", a)
		}
	case AdoptionSynthesis:
		if a.TokensAfter >= a.TokensBefore {
			t.Fatalf("synthesis adoption did not reduce: %+v", a)
		}
	case AdoptionManual:
	default:
		t.Fatalf("adoption has no declared reason: %+v", a)
	}
}

func seededSession(t *testing.T, st *store.Repositories, rows ...api.Message) *api.Session {
	t.Helper()
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append history", st.Transcript.AppendMessages(t.Context(), sess.ID, rows...))
	return sess
}
