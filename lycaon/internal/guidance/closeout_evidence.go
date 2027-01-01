package guidance

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/pkg/api"
)

// CloseoutEvidence is the merged coordinator + worker leg ledger for closeout grounding.
type CloseoutEvidence struct {
	evidence.Ledger
	// LegObservations marks citable worker evidence from legs dispatched in the
	// current intent window.
	LegObservations bool
	// WatchObservations marks citable watch_match receipts delivered in the
	// current intent window.
	WatchObservations bool
	// currentHandles gives each handle observed since the triggering user message
	// its place in the order the session received them.
	currentHandles map[string]int
	// legHandles lists each worker session's handles in this ledger, oldest first.
	legHandles map[string][]string
	// handleToolCalls maps each session-local handle listed on a tool result in
	// history to that tool result's ToolCallID.
	handleToolCalls map[string]string
}

// EvidenceLeg is one worker leg whose ledger a closeout may cite. LegID
// namespaces the leg's handles; without one the child session does.
type EvidenceLeg struct {
	ChildSessionID string
	LegID          string
	// Undated marks a leg whose dispatch date cannot be read. It may be cited,
	// but does not count as an observation of the current intent.
	Undated bool
}

// Namespace is the prefix the leg's handles carry in a merged ledger.
func (l EvidenceLeg) Namespace() string {
	if id := strings.TrimSpace(l.LegID); id != "" {
		return id
	}
	return strings.TrimSpace(l.ChildSessionID)
}

// CloseoutEvidenceReader reads what a closeout may cite: the session's own
// ledger and the ledgers of the worker legs it dispatched. The legs come from
// durable dispatch records, so a compacted transcript never narrows them.
type CloseoutEvidenceReader interface {
	EvidenceLedgerReader
	// WorkerLegs lists the legs a session dispatched at or after since; a zero
	// since lists every leg the session dispatched.
	WorkerLegs(ctx context.Context, parentSessionID string, since time.Time) ([]EvidenceLeg, error)
	// WatchMatches lists watch_match receipt handles whose delivery committed
	// for sessionID at or after since; a zero since lists every committed delivery.
	WatchMatches(ctx context.Context, sessionID string, since time.Time) ([]string, error)
}

// UnionCloseoutEvidence merges the coordinator ledger with the ledgers of the
// worker legs dispatched since the current user intent.
func UnionCloseoutEvidence(ctx context.Context, reader CloseoutEvidenceReader, parentSessionID string, history []api.Message) (CloseoutEvidence, error) {
	out := CloseoutEvidence{Ledger: evidence.InitLedger()}
	parentSessionID = strings.TrimSpace(parentSessionID)
	if reader == nil || parentSessionID == "" {
		return out, nil
	}
	intentTime := userIntentTime(history)
	legs, err := reader.WorkerLegs(ctx, parentSessionID, intentTime)
	if err != nil {
		return CloseoutEvidence{}, err
	}
	undated := func(l EvidenceLeg) bool { return l.Undated }
	out, err = UnionLegEvidence(ctx, reader, slices.DeleteFunc(slices.Clone(legs), undated))
	if err != nil {
		return CloseoutEvidence{}, err
	}
	out.LegObservations = CloseoutLedgerHasCitableEvidence(out)
	out.currentHandles = make(map[string]int, len(out.Handles))
	window := intentWindow(history)
	reported := map[string]bool{}
	for _, message := range window {
		if message.WorkerSummary != nil {
			reported[strings.TrimSpace(message.WorkerSummary.ChildSessionID)] = true
		}
	}
	for _, leg := range legs {
		if child := strings.TrimSpace(leg.ChildSessionID); !reported[child] {
			out.receive(out.legHandles[child]...)
		}
	}
	out.receiveRows(window)
	if slices.ContainsFunc(legs, undated) {
		all, err := UnionLegEvidence(ctx, reader, legs)
		if err != nil {
			return CloseoutEvidence{}, err
		}
		out.Ledger = all.Ledger
	}
	out.handleToolCalls = handleToolCallMap(history)
	watchMatches, err := reader.WatchMatches(ctx, parentSessionID, intentTime)
	if err != nil {
		return CloseoutEvidence{}, err
	}
	out.receive(watchMatches...)
	coordEv, err := reader.LoadLedger(ctx, parentSessionID)
	if err != nil {
		return CloseoutEvidence{}, err
	}
	if len(coordEv.Handles) > 0 {
		evidence.MergeLedger(&out.Ledger, coordEv)
		for _, handle := range watchMatches {
			if h := strings.TrimSpace(handle); h != "" {
				if rec, ok := coordEv.Handles[h]; ok && !rec.IsGate() {
					out.WatchObservations = true
					break
				}
			}
		}
	}
	return out, nil
}

// receive appends handles to the current ones in the order given.
func (e *CloseoutEvidence) receive(handles ...string) {
	for _, handle := range handles {
		handle = strings.TrimSpace(handle)
		if _, known := e.currentHandles[handle]; !known && handle != "" {
			e.currentHandles[handle] = len(e.currentHandles)
		}
	}
}

// receiveRows appends what tool results and worker results in rows delivered.
func (e *CloseoutEvidence) receiveRows(rows []api.Message) {
	for _, message := range rows {
		if message.Role == api.MessageRoleTool {
			e.receive(message.EvidenceHandles...)
		}
		if message.WorkerSummary != nil {
			e.receive(e.legHandles[strings.TrimSpace(message.WorkerSummary.ChildSessionID)]...)
		}
	}
}

// SincePreviousText narrows the current observations to those the model received
// between its previous text in this request and carrierID. A request's first
// text covers the whole request.
func (e CloseoutEvidence) SincePreviousText(ctx context.Context, reader CloseoutEvidenceReader, sessionID string, history []api.Message, carrierID string) (CloseoutEvidence, error) {
	rows, since := intentWindow(history), userIntentTime(history)
	if i := slices.IndexFunc(rows, func(m api.Message) bool { return m.ID == carrierID }); i >= 0 {
		rows = rows[:i]
	}
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Role == api.MessageRoleAssistant && !api.IsAgentNoteMessage(rows[i]) &&
			MidTurnTextHasSpeech(hostmarker.StripParrotedTransportMarkers(rows[i].Content)) {
			rows, since = rows[i+1:], rows[i].CreatedAt
			break
		}
	}
	matches, err := reader.WatchMatches(ctx, strings.TrimSpace(sessionID), since)
	if err != nil {
		return CloseoutEvidence{}, err
	}
	e.currentHandles = map[string]int{}
	e.receiveRows(rows)
	e.receive(matches...)
	return e, nil
}

// AnswersUser reports whether carrierID holds the model's first text since the
// user's newest message, with nothing citable received after that message. Such text
// answers the user, so there is no result it could report.
func AnswersUser(ctx context.Context, reader CloseoutEvidenceReader, sessionID string, history []api.Message, carrierID string) (bool, error) {
	rows := history
	if i := slices.IndexFunc(rows, func(m api.Message) bool { return m.ID == carrierID }); i >= 0 {
		rows = rows[:i]
	}
	for _, row := range slices.Backward(rows) {
		switch {
		case wroteUser(row):
			matches, err := reader.WatchMatches(ctx, strings.TrimSpace(sessionID), row.CreatedAt)
			return err == nil && len(matches) == 0, err
		case row.Role == api.MessageRoleTool && len(row.EvidenceHandles) > 0, row.WorkerSummary != nil:
			return false, nil
		case row.Role == api.MessageRoleAssistant && MidTurnTextHasSpeech(hostmarker.StripParrotedTransportMarkers(row.Content)):
			return false, nil
		}
	}
	return false, nil
}

// wroteUser reports a message the user wrote, whether it opened a request or changed
// the course of a running one.
func wroteUser(row api.Message) bool {
	return api.IsUserIntentMessage(row) ||
		(row.Role == api.MessageRoleUser && row.Kind == api.MessageKindUserContinuation && row.Visibility != api.MessageVisibilityInternal)
}

// CurrentTurnLedger returns a ledger containing only handles observed in the
// current user intent window.
func (e CloseoutEvidence) CurrentTurnLedger() evidence.Ledger {
	out := evidence.InitLedger()
	for handle := range e.currentHandles {
		if rec, ok := e.Handles[handle]; ok {
			out.Handles[handle] = rec
		}
	}
	for path, handles := range e.ByPath {
		for _, handle := range handles {
			if _, current := e.currentHandles[handle]; current {
				out.ByPath[path] = append(out.ByPath[path], handle)
			}
		}
	}
	return out
}

// IntentWindowHasObservations reports whether the current intent window holds
// any citable observation from tools, dispatched worker legs, or watch matches.
// Both mid-turn notes and closeouts use this rule.
func IntentWindowHasObservations(history []api.Message, ev CloseoutEvidence) bool {
	return IntentWindowHasCitableObservations(history) || ev.LegObservations || ev.WatchObservations
}

// userIntentTime is when the current user intent arrived, or zero when the
// history holds none and every leg of the session counts.
func userIntentTime(history []api.Message) time.Time {
	if i := api.UserIntentBoundary(history); i > 0 {
		return history[i-1].CreatedAt
	}
	return time.Time{}
}

// UnionLegEvidence merges the ledgers of worker legs, each under its namespace.
func UnionLegEvidence(ctx context.Context, reader EvidenceLedgerReader, legs []EvidenceLeg) (CloseoutEvidence, error) {
	out := CloseoutEvidence{Ledger: evidence.InitLedger()}
	if reader == nil {
		return out, nil
	}
	seen := map[string]struct{}{}
	for _, leg := range legs {
		childID := strings.TrimSpace(leg.ChildSessionID)
		if childID == "" {
			continue
		}
		if _, dup := seen[childID]; dup {
			continue
		}
		seen[childID] = struct{}{}
		childEv, err := reader.LoadLedger(ctx, childID)
		if err != nil {
			return out, err
		}
		if len(childEv.Handles) == 0 {
			continue
		}
		legLedger := evidence.NamespaceLedger(childEv, leg.Namespace())
		if out.legHandles == nil {
			out.legHandles = map[string][]string{}
		}
		handles := evidence.HandlesNewestFirst(legLedger)
		slices.Reverse(handles)
		out.legHandles[childID] = handles
		evidence.MergeLedger(&out.Ledger, legLedger)
	}
	return out, nil
}

// Unscoped worker-leg ledgers contain only their supplied legs. Once a
// coordinator intent is known, earlier observations require a resolved citation.
func (ev CloseoutEvidence) ledgerForReport(cited map[string]bool) evidence.Ledger {
	if ev.currentHandles == nil {
		return ev.Ledger
	}
	order := make([]string, 0, len(ev.currentHandles)+len(cited))
	for _, handle := range evidence.HandlesSorted(ev.Ledger) {
		if _, current := ev.currentHandles[handle]; current || cited[handle] {
			order = append(order, handle)
		}
	}
	// A cited earlier observation precedes everything current.
	arrival := func(handle string) int {
		if place, current := ev.currentHandles[handle]; current {
			return place
		}
		return -1
	}
	slices.SortStableFunc(order, func(a, b string) int { return cmp.Compare(arrival(a), arrival(b)) })
	rows := make([]evidence.Record, 0, len(order))
	unavailable := map[string]struct{}{}
	for _, handle := range order {
		rows = append(rows, ev.Handles[handle])
		if ev.BodyUnavailable(handle) {
			unavailable[handle] = struct{}{}
		}
	}
	out := evidence.AssembleLedgerWithUnavailable(rows, unavailable)
	out.SetObservationOrder(order)
	return out
}

func (ev CloseoutEvidence) BindCurrentSample(report CoordinatorCompletionReport, roots evidence.CitationRoots) (CoordinatorCompletionReport, *api.CitationGrounding) {
	fresh := ev.ledgerForReport(nil)
	report = BindObservedSample(report, fresh, roots)
	grounding := BuildObservedAutobindGrounding(roots, fresh, report)
	if grounding != nil {
		for i := range grounding.CitedEvidence {
			grounding.CitedEvidence[i].ToolCallID = ev.toolCallIDForHandle(grounding.CitedEvidence[i].Handle)
		}
	}
	return report, grounding
}

func handleToolCallMap(history []api.Message) map[string]string {
	var out map[string]string
	for _, msg := range history {
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
			continue
		}
		callID := strings.TrimSpace(msg.ToolResult.ToolCallID)
		if callID == "" {
			continue
		}
		for _, handle := range msg.EvidenceHandles {
			handle = strings.TrimSpace(handle)
			if handle == "" || evidence.IsLegNamespacedHandle(handle) {
				continue
			}
			if out == nil {
				out = make(map[string]string)
			}
			if _, seen := out[handle]; seen {
				continue
			}
			out[handle] = callID
		}
	}
	return out
}

func (ev CloseoutEvidence) toolCallIDForHandle(handle string) string {
	handle = strings.TrimSpace(handle)
	if handle == "" || evidence.IsLegNamespacedHandle(handle) {
		return ""
	}
	return ev.handleToolCalls[handle]
}
