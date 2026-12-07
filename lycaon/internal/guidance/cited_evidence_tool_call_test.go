package guidance_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func makeCitedEvidenceRecord(kind string, seq int, path string) evidence.Record {
	handle := fmt.Sprintf("%s#%d", kind, seq)
	if kind == "read" {
		return evidence.Record{
			Handle:     handle,
			Kind:       "read",
			SourceTool: "read",
			Shape:      evidence.ShapeFileRegion,
			Path:       path,
			Body:       []string{"1|observed line"},
			LineRanges: []evidence.LineRange{{Start: 1, End: 1}},
		}
	}
	return evidence.Record{
		Handle:     handle,
		Kind:       kind,
		SourceTool: kind,
		Shape:      evidence.ShapeOpaque,
		Body:       []string{fmt.Sprintf("output for %s", handle)},
	}
}

type citedEvidenceTrial struct {
	history        []api.Message
	ledgers        map[string]evidence.Ledger
	legs           []guidance.EvidenceLeg
	expectedCallID map[string]string
	allHandles     []string
}

func buildCitedEvidenceTrial(trial int) citedEvidenceTrial {
	kinds := []string{"read", "command", "page", "recall"}
	rng := rand.New(rand.NewPCG(20261206, uint64(0x13+trial)))
	withCompactionGap := trial%2 == 1
	var (
		history        []api.Message
		coordRecords   []evidence.Record
		expectedCallID = map[string]string{}
		mintedInOrder  []string
		allHandles     []string
		seqByKind      = map[string]int{}
		callSeq        = 0
		ts             = int64(1000)
	)

	nextRecord := func() evidence.Record {
		kind := kinds[rng.IntN(len(kinds))]
		seqByKind[kind]++
		seq := seqByKind[kind]
		rec := makeCitedEvidenceRecord(kind, seq, fmt.Sprintf("pkg/t%d/f_%d.go", trial, seq))
		coordRecords = append(coordRecords, rec)
		allHandles = append(allHandles, rec.Handle)
		return rec
	}

	// Optional compacted-away records: present in the session ledger,
	// absent from history. Also include an assistant message whose text
	// mentions the handle and a fake call id to verify nothing is inferred
	// from prose.
	if withCompactionGap {
		nCompacted := 1 + rng.IntN(3)
		var compactedHandles []string
		for range nCompacted {
			rec := nextRecord()
			compactedHandles = append(compactedHandles, rec.Handle)
		}
		ts += 10
		history = append(history, api.Message{
			ID:        "compaction-summary",
			Role:      api.MessageRoleAssistant,
			Content:   fmt.Sprintf("Earlier call_fake_compacted minted %s.", strings.Join(compactedHandles, ", ")),
			CreatedAt: time.Unix(ts, 0).UTC(),
		})
	}

	nTurns := 1 + rng.IntN(3)
	for turn := range nTurns {
		ts += 10
		history = append(history, api.Message{
			ID:        fmt.Sprintf("u-%d", turn),
			Role:      api.MessageRoleUser,
			Content:   fmt.Sprintf("turn %d", turn),
			CreatedAt: time.Unix(ts, 0).UTC(),
		})

		nToolResults := 2 + rng.IntN(6)
		for j := range nToolResults {
			callSeq++
			callID := fmt.Sprintf("call_%02d_%02d", trial, callSeq)
			// Interleave tool results minting 0, 1, and several handles.
			var nHandles int
			switch rng.IntN(3) {
			case 0:
				nHandles = 0
			case 1:
				nHandles = 1
			default:
				nHandles = 2 + rng.IntN(4)
			}

			var handles []string
			for range nHandles {
				rec := nextRecord()
				handles = append(handles, rec.Handle)
			}

			// Occasionally re-list an earlier handle on a later tool result
			// to verify the first non-empty ToolCallID wins.
			if len(mintedInOrder) > 0 && rng.IntN(4) == 0 {
				relisted := mintedInOrder[rng.IntN(len(mintedInOrder))]
				handles = append(handles, relisted)
			}

			// Occasionally omit ToolCallID to ensure empty call id stays empty.
			toolRes := &api.ToolResult{
				Tool:       "command",
				ToolCallID: callID,
				Outcome:    api.ToolResultOutcomeCompleted,
			}
			if rng.IntN(8) == 0 {
				toolRes.ToolCallID = ""
			}

			history = append(history, api.Message{
				ID:              fmt.Sprintf("t-%d-%d", turn, j),
				Role:            api.MessageRoleTool,
				EvidenceHandles: handles,
				ToolResult:      toolRes,
			})
			if toolRes.ToolCallID != "" {
				for _, h := range handles {
					if _, seen := expectedCallID[h]; !seen {
						expectedCallID[h] = toolRes.ToolCallID
						mintedInOrder = append(mintedInOrder, h)
					}
				}
			}
		}
	}

	// Add a worker leg whose local handle names collide with the parent's
	// ("read#1", "command#1") to verify leg-namespaced handles are never
	// looked up in the session's handle-to-call map.
	legRecords := []evidence.Record{
		makeCitedEvidenceRecord("read", 1, fmt.Sprintf("worker/t%d/w.go", trial)),
		makeCitedEvidenceRecord("command", 1, ""),
	}
	ledgers := map[string]evidence.Ledger{
		"parent":  evidence.AssembleLedger(coordRecords),
		"child-1": evidence.AssembleLedger(legRecords),
	}
	legs := []guidance.EvidenceLeg{{ChildSessionID: "child-1", LegID: "leg-a"}}
	allHandles = append(allHandles, "leg-a:read#1", "leg-a:command#1")

	return citedEvidenceTrial{
		history:        history,
		ledgers:        ledgers,
		legs:           legs,
		expectedCallID: expectedCallID,
		allHandles:     allHandles,
	}
}

func assertCitedEvidenceToolCallIDs(
	t *testing.T,
	label string,
	items []api.CitationGroundingCitedEvidence,
	expectedCallID map[string]string,
) {
	t.Helper()
	for _, item := range items {
		var want string
		if !evidence.IsLegNamespacedHandle(item.Handle) {
			want = expectedCallID[item.Handle]
		}
		if item.ToolCallID != want {
			t.Fatalf("%s: handle %q tool_call_id = %q, want %q", label, item.Handle, item.ToolCallID, want)
		}
	}
}

// TestCitedEvidenceToolCallIDInvariant proves I3: for any history, each cited
// handle's tool_call_id equals the call id of the tool result message that
// first lists the handle, and is empty when no message in that history lists it
// or the handle is leg-namespaced.
func TestCitedEvidenceToolCallIDInvariant(t *testing.T) {
	t.Parallel()

	for trial := range 64 {
		t.Run(fmt.Sprintf("generated_%02d", trial), func(t *testing.T) {
			t.Parallel()

			tc := buildCitedEvidenceTrial(trial)
			ev, err := guidance.UnionCloseoutEvidence(
				context.Background(),
				staticCloseoutReader{ledgers: tc.ledgers, legs: tc.legs},
				"parent",
				tc.history,
			)
			testutil.FailErr(t, "union closeout evidence", err)

			// Build citations covering every handle (in-history, compacted-away,
			// missing-call-id, re-listed, leg-namespaced) plus an unknown handle.
			// Place leg-namespaced handles first in noteTokens so they are always
			// exercised within CoordinatorCompletionReport.Normalize's wire cap.
			var cited []guidance.CoordinatorCitedEvidence
			noteTokens := []string{"[leg-a:read#1]", "[leg-a:command#1]"}
			for _, h := range tc.allHandles {
				cited = append(cited, guidance.CoordinatorCitedEvidence{Evidence: h})
				if !evidence.IsLegNamespacedHandle(h) {
					noteTokens = append(noteTokens, "["+h+"]")
				}
			}
			cited = append(cited, guidance.CoordinatorCitedEvidence{Evidence: "command#9999"})

			wire := guidance.ResolveCitedEvidenceForWire(evidence.CitationRoots{}, ev, cited)
			if len(wire) != len(tc.allHandles) {
				t.Fatalf("resolved %d cited items, want %d", len(wire), len(tc.allHandles))
			}
			assertCitedEvidenceToolCallIDs(t, "ResolveCitedEvidenceForWire", wire, tc.expectedCallID)

			report := guidance.CoordinatorCompletionReport{
				Synthesis:     "Grounded summary.",
				CitedEvidence: cited[:len(tc.allHandles)],
			}
			eval := guidance.EvaluateCloseoutCitations(evidence.CitationRoots{}, "implement_synthesis", report, ev)
			grounding := guidance.BuildCloseoutCitationGrounding(evidence.CitationRoots{}, "implement_synthesis", report, ev, eval)
			if grounding == nil {
				t.Fatalf("expected non-nil grounding")
			}
			assertCitedEvidenceToolCallIDs(t, "BuildCloseoutCitationGrounding", grounding.CitedEvidence, tc.expectedCallID)

			// Mid-turn note path: AuditMidTurnNote must populate ToolCallID identically.
			noteAudit := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{
				Text:              "Progress update covering " + strings.Join(noteTokens, ", ") + ".",
				SurfaceID:         "implement_synthesis",
				Evidence:          ev,
				CitationsRequired: true,
			})
			if noteAudit.Outcome != guidance.MidTurnPublish || noteAudit.Grounding == nil {
				t.Fatalf("AuditMidTurnNote outcome = %q code = %q grounding = %v, want publish", noteAudit.Outcome, noteAudit.Code, noteAudit.Grounding)
			}
			if len(noteAudit.Grounding.CitedEvidence) == 0 || len(noteAudit.Grounding.CitedEvidence) != len(grounding.CitedEvidence) {
				t.Fatalf("AuditMidTurnNote cited_evidence count = %d, want %d", len(noteAudit.Grounding.CitedEvidence), len(grounding.CitedEvidence))
			}
			assertCitedEvidenceToolCallIDs(t, "AuditMidTurnNote", noteAudit.Grounding.CitedEvidence, tc.expectedCallID)

			_, boundGrounding := ev.BindCurrentSample(
				guidance.CoordinatorCompletionReport{Synthesis: "Host-attached summary."},
				evidence.CitationRoots{},
			)
			if boundGrounding != nil {
				assertCitedEvidenceToolCallIDs(t, "BindCurrentSample", boundGrounding.CitedEvidence, tc.expectedCallID)
			}
		})
	}
}
