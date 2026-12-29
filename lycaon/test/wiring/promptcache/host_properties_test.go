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
	"github.com/lycaon/lycaon/test/wiring"
)

// sentLayout is the host's own account of one request's prompt, read from the
// request it handed the provider: each message's assembly tier and content
// digest, the typed change receipts the history projection attached, and the
// compaction generation the history was built from.
type sentLayout struct {
	call            string
	selection       modelcall.ToolSelection
	standing        modelcall.StandingState
	history         modelcall.HistoryCutState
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

// hostSendFacts is what a capture records beside the wire: the request's layout.
type hostSendFacts struct {
	Layout *sentLayout `json:"layout,omitempty"`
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
		layout.history = prov.History.Clone()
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
	boot    int
	session string
	layout  sentLayout
}

// hostSendLedger records every session send of a host matrix cell so the
// generation (P3) and append-only (P4) properties are judged from the host's
// recorded layouts and receipts, with no predicted numbers.
type hostSendLedger struct {
	layouts sync.Map
	route   string
	mu      sync.Mutex
	harness *wiring.Harness
	boot    int
	sends   []hostSend
	errs    []string
}

func newHostSendLedger(t *testing.T, route string) *hostSendLedger {
	l := &hostSendLedger{route: route}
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
func (l *hostSendLedger) observe(_ context.Context, prod modelcall.SessionProducerKind, sessID, routeID, logicalID string, _ []byte) *hostSendFacts {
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
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.sends) - 1; i >= 0; i-- {
		previous := l.sends[i]
		if previous.boot == boot && previous.session == sessID {
			if layout.history.Present {
				facts, _ := layout.history.Transition(previous.layout.history, previous.layout.history.Present)
				layout.Change = facts.Change
			}
			layout.Receipts = slices.Concat(layout.Receipts, transitionReceipts(previous.layout, layout))
			break
		}
	}
	l.sends = append(l.sends, hostSend{boot: boot, session: sessID, layout: layout})
	return &hostSendFacts{Layout: &layout}
}

func (l *hostSendLedger) fail(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, fmt.Sprintf(format, args...))
}

// validate returns every violation of the adoption and append-only properties
// recorded for the cell, or nil when all sessions satisfy them.
func (l *hostSendLedger) validate(cellID string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var violations []string
	for _, e := range l.errs {
		violations = append(violations, fmt.Sprintf("%s: %s", cellID, e))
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
		violations = append(violations, checkGenerations(cellID, sessID, sends)...)
		violations = append(violations, checkAppendOnly(cellID, sessID, sends)...)
	}
	if len(violations) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(violations, "\n"))
}

// check asserts the adoption and append-only properties over every session
// the cell sent for, reporting failures on t and returning any violation error.
func (l *hostSendLedger) check(t *testing.T, cellID string) error {
	t.Helper()
	err := l.validate(cellID)
	if err != nil {
		for _, line := range strings.Split(err.Error(), "\n") {
			t.Errorf("%s", line)
		}
	}
	return err
}

// checkGenerations is P3: within one boot, no request is built from an older
// compaction generation than the session's previous request.
func checkGenerations(cellID, sessID string, sends []hostSend) []string {
	var out []string
	for i := 1; i < len(sends); i++ {
		prev, cur := sends[i-1], sends[i]
		if prev.boot == cur.boot && cur.layout.Generation < prev.layout.Generation {
			out = append(out, fmt.Sprintf("%s session %s: send %d is built from generation %d after generation %d", cellID, sessID, i, cur.layout.Generation, prev.layout.Generation))
		}
	}
	return out
}

// P4 compares adjacent sends within the same session and boot.
func checkAppendOnly(cellID, sessID string, sends []hostSend) []string {
	var out []string
	for i := 1; i < len(sends); i++ {
		prev, cur := sends[i-1], sends[i]
		if prev.boot != cur.boot {
			continue
		}
		if err := validateAppendOnly(prev.layout, cur.layout); err != nil {
			out = append(out, fmt.Sprintf("%s session %s: send %d: %v (change %q, receipts %s)", cellID, sessID, i, err, cur.layout.Change, receiptKinds(cur.layout.Receipts)))
		}
	}
	return out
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

func TestHostSendLedgerCheckGenerationOrder(t *testing.T) {
	t.Run("backward generation returns error", func(t *testing.T) {
		ledger := newHostSendLedger(t, t.Name())
		ledger.sends = []hostSend{
			{boot: 1, session: "s1", layout: sentLayout{Generation: 2}},
			{boot: 1, session: "s1", layout: sentLayout{Generation: 1}},
		}
		err := ledger.validate("fixture/cell")
		if err == nil || !strings.Contains(err.Error(), "generation 1 after generation 2") {
			t.Fatalf("validate backward generation = %v, want generation regression error", err)
		}
	})

	t.Run("non-decreasing generation passes", func(t *testing.T) {
		ledger := newHostSendLedger(t, t.Name())
		ledger.sends = []hostSend{
			{boot: 1, session: "s1", layout: sentLayout{Generation: 1}},
			{boot: 1, session: "s1", layout: sentLayout{Generation: 2}},
		}
		if err := ledger.check(t, "fixture/cell"); err != nil {
			t.Fatalf("check valid generations = %v, want nil", err)
		}
	})
}
