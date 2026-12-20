package promptcache

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/test/wiring"
)

// wireEstimatorTolerance is how far below the compaction trigger a send's
// four-characters-per-token wire size may sit and still count as the crossing
// that admits a budget adoption: the host decides on its own token estimate,
// which the wire proxy approximates within a quarter.
const wireEstimatorTolerance = 0.25

// sentLayout is the host's own account of one request's prompt, read from the
// request it handed the provider: each message's assembly tier and content
// digest, the typed change receipts the history projection attached, and the
// compaction generation the history was built from.
type sentLayout struct {
	call            string
	selection       modelcall.ToolSelection
	standing        modelcall.StandingState
	tools           []modelcall.PromptSourceEntry
	standingEntries []modelcall.PromptSourceEntry
	Generation      int                 `json:"generation"`
	Change          string              `json:"change,omitempty"`
	Sources         []sentLayoutSource  `json:"sources"`
	Receipts        []sentLayoutReceipt `json:"receipts,omitempty"`
}

type sentLayoutSource struct {
	ID      string `json:"id"`
	Tier    string `json:"tier"`
	From    int64  `json:"from,omitempty"`
	Through int64  `json:"through,omitempty"`
	Digest  string `json:"digest"`
}

type sentLayoutReceipt struct {
	Tier      string `json:"tier,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Revision  string `json:"revision,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	Previous  string `json:"previous,omitempty"`
	Current   string `json:"current,omitempty"`
	Before    string `json:"before,omitempty"`
	After     string `json:"after,omitempty"`
	Kind      string `json:"kind"`
	Source    string `json:"source,omitempty"`
	From      int64  `json:"from,omitempty"`
	Through   int64  `json:"through,omitempty"`
}

// hostSendFacts is what a capture records beside the wire: the request's
// layout and the session's adoptions known when the request arrived.
type hostSendFacts struct {
	Layout    *sentLayout        `json:"layout,omitempty"`
	Adoptions []history.Adoption `json:"adoptions,omitempty"`
}

// Each matrix route owns its layouts for the lifetime of the cell.
var sentLayouts sync.Map

func recordSentLayout(routeID, logicalID string, req modelcall.CompletionRequest) {
	owner, ok := sentLayouts.Load(routeID)
	if !ok {
		return
	}
	layout := sentLayout{call: logicalID, Generation: req.Debug.HistoryCut.Generation, Change: req.Debug.HistoryCut.Change}
	if prov := req.Provenance; prov != nil {
		layout.selection = prov.ToolSelection
		layout.standing = prov.Standing.Clone()
		// Recompute offers from the dispatched tools independently of the builder's side table.
		layout.tools = modelcall.BuildPromptProvenance(nil, req.Tools, "", "", "").Sources
		for _, src := range prov.Sources {
			if src.Tier == modelcall.PromptSourceTierStanding {
				layout.standingEntries = append(layout.standingEntries, src)
			}
			layout.Sources = append(layout.Sources, sentLayoutSource{ID: src.SourceID, Tier: string(src.Tier),
				From: src.OrdFrom, Through: src.OrdThrough, Digest: hex.EncodeToString(src.ContentDigest[:])})
		}
		for _, r := range prov.Receipts {
			layout.Receipts = append(layout.Receipts, sentLayoutReceipt{Kind: string(r.Kind), Tier: string(r.Tier), Source: r.SourceID, Reason: r.Reason, Revision: r.Revision, RequestID: r.RequestID, From: r.OrdFrom, Through: r.OrdThrough})
		}
	}
	owner.(*hostSendLedger).layouts.Store(logicalID, layout)
}

// Change receipts that admit a cut in history: a published summary at
// adoption, and the fit's forced advances and omission notices.
var historyCutReceipts = map[string]bool{
	string(modelcall.ReceiptSummaryPublished):   true,
	string(modelcall.ReceiptFitCutoffAdvanced):  true,
	string(modelcall.ReceiptTailCutoffAdvanced): true,
	string(modelcall.ReceiptWorkingSetAdvanced): true,
	string(modelcall.ReceiptOmissionInterval):   true,
	string(modelcall.ReceiptToolBodyProjected):  true,
}

// hostSend is one session send as the loopback provider received it.
type hostSend struct {
	boot      int
	session   string
	tokens    int
	layout    sentLayout
	adoptions []history.Adoption
}

// hostSendLedger records every session send of a host matrix cell so the
// adoption (P3) and append-only (P4) properties are judged from the host's
// recorded layouts, receipts and adoptions, with no predicted numbers.
type hostSendLedger struct {
	layouts  sync.Map
	route    string
	mu       sync.Mutex
	harness  *wiring.Harness
	boot     int
	triggers map[string]int
	sends    []hostSend
	errs     []string
}

func newHostSendLedger(t *testing.T, route string) *hostSendLedger {
	l := &hostSendLedger{route: route, triggers: map[string]int{}}
	if _, loaded := sentLayouts.LoadOrStore(route, l); loaded {
		t.Fatalf("duplicate capture route %q", route)
	}
	t.Cleanup(func() { sentLayouts.CompareAndDelete(route, l) })
	return l
}

// bind points the ledger at the boot now serving the cell.
func (l *hostSendLedger) bind(h *wiring.Harness) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.harness != h {
		l.harness = h
		l.boot++
	}
}

// observe records a send that carries session history and returns the host
// facts its capture records. Utility calls are one-shot and carry none.
func (l *hostSendLedger) observe(ctx context.Context, prod modelcall.SessionProducerKind, sessID, routeID, logicalID string, raw []byte) *hostSendFacts {
	if prod != modelcall.ProducerCoordinator && prod != modelcall.ProducerWorker {
		return nil
	}
	l.mu.Lock()
	h, boot := l.harness, l.boot
	l.mu.Unlock()
	if h == nil || sessID == "" {
		l.fail("send for session %q arrived before any boot was bound", sessID)
		return nil
	}
	value, ok := l.layouts.Load(logicalID)
	if !ok || l.route != routeID {
		l.fail("send %s for session %s carries no host layout", logicalID, sessID)
		return nil
	}
	layout := value.(sentLayout)
	if len(layout.Sources) == 0 {
		l.fail("send %s for session %s carries no prompt sources", logicalID, sessID)
	}
	sess, err := h.Store.Sessions.Get(ctx, sessID)
	if err != nil {
		l.fail("load session %s for its compaction trigger: %v", sessID, err)
		return nil
	}
	trigger := h.Sessions.Manager.Limits.Compaction(ctx, sess).CompactionTriggerTokens()
	adoptions := h.Sessions.Manager.Runner.History.Adoptions(sessID)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.triggers[sessID]; !ok {
		l.triggers[sessID] = trigger
	}
	for i := len(l.sends) - 1; i >= 0; i-- {
		previous := l.sends[i]
		if previous.boot == boot && previous.session == sessID {
			layout.Receipts = slices.Concat(layout.Receipts, transitionReceipts(previous.layout, layout))
			break
		}
	}
	l.sends = append(l.sends, hostSend{boot: boot, session: sessID, tokens: max(1, len(raw)/4), layout: layout, adoptions: adoptions})
	return &hostSendFacts{Layout: &layout, Adoptions: adoptions}
}

func (l *hostSendLedger) fail(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, fmt.Sprintf(format, args...))
}

// check asserts P3 and P4 over every session the cell sent for.
func (l *hostSendLedger) check(t *testing.T, cellID string) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.errs {
		t.Errorf("%s: %s", cellID, e)
	}
	bySession := map[string][]hostSend{}
	var order []string
	for _, s := range l.sends {
		if _, ok := bySession[s.session]; !ok {
			order = append(order, s.session)
		}
		bySession[s.session] = append(bySession[s.session], s)
	}
	for _, sessID := range order {
		sends := bySession[sessID]
		l.checkAdoptions(t, cellID, sessID, sends)
		checkAppendOnly(t, cellID, sessID, sends)
	}
}

// checkAdoptions is P3: every generation a request is built from carries a
// recorded adoption whose declared condition holds. A budget adoption needs
// its own wire-measured crossing of the session's trigger since the previous
// adoption; row pressure needs rows past the tail bound or further pages; an
// oversized-chunk adoption needs a reduced chunk; a synthesis must shrink.
func (l *hostSendLedger) checkAdoptions(t *testing.T, cellID, sessID string, sends []hostSend) {
	t.Helper()
	trigger := l.triggers[sessID]
	threshold := int(float64(trigger) * (1 - wireEstimatorTolerance))
	lastCrossing, lastAdoption := -1, 0
	for i := 1; i < len(sends); i++ {
		prev, cur := sends[i-1], sends[i]
		if prev.boot != cur.boot {
			lastCrossing, lastAdoption = i-1, i
			continue
		}
		if cur.layout.Generation < prev.layout.Generation {
			t.Errorf("%s session %s: send %d is built from generation %d after generation %d", cellID, sessID, i, cur.layout.Generation, prev.layout.Generation)
			continue
		}
		for g := prev.layout.Generation + 1; g <= cur.layout.Generation; g++ {
			a, ok := adoptionFor(cur.adoptions, g)
			if !ok {
				t.Errorf("%s session %s: send %d is built from generation %d, which has no recorded adoption", cellID, sessID, i, g)
				continue
			}
			switch a.Reason {
			case history.AdoptionBudget:
				crossing := -1
				for j := max(lastAdoption, lastCrossing+1); j < i; j++ {
					if trigger > 0 && sends[j].tokens >= threshold {
						crossing = j
						break
					}
				}
				if crossing < 0 {
					t.Errorf("%s session %s: budget adoption of generation %d at send %d has no send since send %d at or near the %d-token trigger",
						cellID, sessID, g, i, max(lastAdoption, lastCrossing+1), trigger)
					continue
				}
				lastCrossing = crossing
			case history.AdoptionRowPressure:
				if !a.MorePages && a.Rows <= a.MaxRows {
					t.Errorf("%s session %s: row-pressure adoption of generation %d has %d rows within its %d-row bound", cellID, sessID, g, a.Rows, a.MaxRows)
				}
			case history.AdoptionOversizedChunk:
				if a.ChunksCompacted == 0 {
					t.Errorf("%s session %s: oversized-chunk adoption of generation %d reduced no chunk", cellID, sessID, g)
				}
			case history.AdoptionSynthesis:
				if a.TokensAfter >= a.TokensBefore {
					t.Errorf("%s session %s: synthesis adoption of generation %d grew from %d to %d tokens", cellID, sessID, g, a.TokensBefore, a.TokensAfter)
				}
			default:
				t.Errorf("%s session %s: generation %d was adopted for %q, which the workload never requests", cellID, sessID, g, a.Reason)
			}
		}
		if cur.layout.Generation != prev.layout.Generation {
			lastAdoption = i - 1
		}
	}
}

func adoptionFor(adoptions []history.Adoption, generation int) (history.Adoption, bool) {
	for _, a := range adoptions {
		if a.Generation == generation {
			return a, true
		}
	}
	return history.Adoption{}, false
}

// P4 compares adjacent sends within the same session and boot.
func checkAppendOnly(t *testing.T, cellID, sessID string, sends []hostSend) {
	t.Helper()
	for i := 1; i < len(sends); i++ {
		prev, cur := sends[i-1], sends[i]
		if prev.boot != cur.boot {
			continue
		}
		if err := validateAppendOnly(prev.layout, cur.layout); err != nil {
			t.Errorf("%s session %s: send %d: %v (change %q, receipts %s)", cellID, sessID, i, err, cur.layout.Change, receiptKinds(cur.layout.Receipts))
		}
	}
}

func validateAppendOnly(previous, current sentLayout) error {
	if err := validateToolTransitions(previous, current); err != nil {
		return err
	}
	if err := validateStandingTransitions(previous, current); err != nil {
		return err
	}
	adopted := current.Generation != previous.Generation
	before := keptAheadOfTurn(previous.Sources, current.Receipts, adopted)
	after := keptAheadOfTurn(current.Sources, current.Receipts, adopted)
	for k, src := range before {
		if k >= len(after) {
			return fmt.Errorf("drops %s (%s tier) with no cut recorded", src.ID, src.Tier)
		}
		if after[k].Tier != src.Tier || after[k].Digest != src.Digest {
			return fmt.Errorf("replaces %s (%s tier) with %s and no cut recorded", src.ID, src.Tier, after[k].ID)
		}
	}
	return nil
}

// keptAheadOfTurn returns the sources ahead of the turn-context tier that no
// receipt of the later request names as cut.
func keptAheadOfTurn(sources []sentLayoutSource, receipts []sentLayoutReceipt, adopted bool) []sentLayoutSource {
	var out []sentLayoutSource
	for _, src := range sources {
		switch modelcall.PromptSourceTier(src.Tier) {
		case modelcall.PromptSourceTierTools, modelcall.PromptSourceTierStanding, modelcall.PromptSourceTierTail, modelcall.PromptSourceTierProviderInserted:
			continue
		case modelcall.PromptSourceTierHistory:
			if adopted || namedAsCut(src, receipts) {
				continue
			}
		}
		out = append(out, src)
	}
	return out
}

func namedAsCut(src sentLayoutSource, receipts []sentLayoutReceipt) bool {
	for _, r := range receipts {
		if r.Tier != string(modelcall.PromptSourceTierHistory) || !historyCutReceipts[r.Kind] {
			continue
		}
		if r.Source != "" && r.Source == src.ID {
			return true
		}
		if r.From > 0 && src.From > 0 && src.From >= r.From && src.Through <= r.Through {
			return true
		}
	}
	return false
}

func receiptKinds(receipts []sentLayoutReceipt) string {
	var kinds []string
	for _, r := range receipts {
		kinds = append(kinds, r.Kind)
	}
	if len(kinds) == 0 {
		return "none"
	}
	return strings.Join(kinds, ",")
}
