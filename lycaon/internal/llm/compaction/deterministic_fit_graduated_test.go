package compaction

import (
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// Each row costs ~25 tokens, so budgets translate cleanly into row counts.
func fitRows(n int) []ContextMessage {
	out := make([]ContextMessage, n)
	for i := range out {
		out[i] = ContextMessage{
			Role:    string(api.MessageRoleAssistant),
			Content: strings.Repeat("x", 100),
		}
	}
	return out
}

func fitCfg() CompactionConfig {
	return CompactionConfig{KeepRecentMessages: 16}
}

// fitDistinctBody gives every row the same token cost with different bytes, so a
// moved retained window is visible while budgets stay predictable.
func fitDistinctBody(i int) string {
	tag := strings.Repeat("x", 90)
	return tag + strings.Repeat("y", 10-len(strconv.Itoa(i))) + strconv.Itoa(i)
}

// Small overflow drops one stable block without collapsing to the floor.
func TestDeterministicFitDropsOnlyWhatIsNeeded(t *testing.T) {
	msgs := fitRows(200)
	total := EstimateMessagesTokens(msgs)
	perRow := EstimateMessagesTokens(msgs[:1])

	// Budget that requires shedding roughly ten rows.
	budget := total - perRow*10
	out := DeterministicFitWithReserve(t.Context(), fitCfg(), msgs, budget, 0)

	if got := EstimateMessagesTokens(out); got > budget {
		t.Fatalf("fit returned %d tokens over budget %d", got, budget)
	}
	if len(out) == len(msgs) {
		t.Fatal("fit dropped nothing while over budget")
	}
	// At most one block beyond what a minimal fit would have shed.
	if minKeep := len(msgs) - 10 - fitDropBlockMessages; len(out) < minKeep {
		t.Fatalf("kept %d of %d rows for a ten-row overflow; want >= %d "+
			"(one block past minimal)", len(out), len(msgs), minKeep)
	}
	// Retain well above the floor.
	if len(out) <= fitCfg().KeepRecentMessages*4 {
		t.Fatalf("kept only %d rows — that is the pre-graduated collapse", len(out))
	}
}

// The graduated path must still keep the result under budget at every scale, and
// must never dip below the KeepRecentMessages floor while doing it.
func TestDeterministicFitHonorsBudgetAndFloorAcrossScales(t *testing.T) {
	msgs := fitRows(300)
	total := EstimateMessagesTokens(msgs)
	for _, frac := range []int{95, 75, 50, 25, 10, 2} {
		budget := total * frac / 100
		out := DeterministicFitWithReserve(t.Context(), fitCfg(), msgs, budget, 0)
		got := EstimateMessagesTokens(out)
		retained := len(out) - countTrimNotices(out)
		if got > budget && retained > fitCfg().KeepRecentMessages {
			t.Fatalf("frac %d%%: %d tokens over budget %d with %d rows still kept",
				frac, got, budget, len(out))
		}
		if retained < fitCfg().KeepRecentMessages {
			t.Fatalf("frac %d%%: retained %d rows below the floor", frac, retained)
		}
		if len(out) > len(msgs) {
			t.Fatalf("frac %d%%: fit grew the history to %d rows", frac, len(out))
		}
	}
}

// The retained window must not move as the transcript grows turn by turn. The
// provider caches everything after the system block, so a drop point that advances
// every turn re-sends the whole history uncached.
func TestDeterministicFitKeepsRetainedWindowStableWhileGrowing(t *testing.T) {
	cfg := fitCfg()
	msgs := fitRows(200)
	perRow := EstimateMessagesTokens(msgs[:1])
	budget := EstimateMessagesTokens(msgs) - perRow*20

	firstRetained := func(out []ContextMessage) string {
		prefix := strings.Repeat("x", 90)
		for _, m := range out {
			if strings.HasPrefix(m.Content, prefix) {
				return m.Content
			}
		}
		return ""
	}

	// Give each row distinct content so a moved window is detectable.
	for i := range msgs {
		msgs[i].Content = fitDistinctBody(i)
	}

	base := DeterministicFitWithReserve(t.Context(), cfg, msgs, budget, 0)
	baseHead := firstRetained(base)
	if baseHead == "" {
		t.Fatal("base retained window contained no history row")
	}
	moves := 0
	grown := msgs
	for turn := 0; turn < 20; turn++ {
		// Two more rows per turn, the usual assistant + tool pair.
		grown = append(grown, ContextMessage{
			Role: string(api.MessageRoleAssistant), Content: fitDistinctBody(1000 + turn*2),
		}, ContextMessage{
			Role: string(api.MessageRoleTool), Content: fitDistinctBody(1001 + turn*2),
		})
		got := firstRetained(DeterministicFitWithReserve(t.Context(), cfg, grown, budget, 0))
		if got != baseHead {
			moves++
			baseHead = got
		}
	}
	// Block quantization keeps re-anchors rare across gradual growth.
	if moves > 2 {
		t.Fatalf("retained window moved %d times over 20 turns of growth; "+
			"each move re-sends the history uncached", moves)
	}
}

// Monotonicity: a tighter budget never keeps more rows than a looser one.
func TestDeterministicFitMonotonicInBudget(t *testing.T) {
	msgs := fitRows(150)
	total := EstimateMessagesTokens(msgs)
	prev := len(msgs) + 1
	for frac := 100; frac >= 10; frac -= 10 {
		out := DeterministicFitWithReserve(t.Context(), fitCfg(), msgs, total*frac/100, 0)
		if len(out) > prev {
			t.Fatalf("frac %d%% kept %d rows, more than the looser budget's %d", frac, len(out), prev)
		}
		prev = len(out)
	}
}

// A leading compaction checkpoint pair survives the fit — it carries the
// continuation record the rest of the history was summarized into.
func TestDeterministicFitPreservesCheckpointHead(t *testing.T) {
	msgs := append([]ContextMessage{
		{Role: string(api.MessageRoleUser), Content: "checkpoint", ContextMessageCompaction: ContextMessageCompaction{CompactionCheckpoint: true}},
		{Role: string(api.MessageRoleAssistant), Content: "summary of prior work"},
	}, fitRows(100)...)

	out := DeterministicFitWithReserve(t.Context(), fitCfg(), msgs, EstimateMessagesTokens(msgs)/4, 0)
	if len(out) < 2 {
		t.Fatalf("fit returned %d rows", len(out))
	}
	if !out[0].CompactionCheckpoint {
		t.Fatal("checkpoint row was dropped")
	}
	if out[1].Content != "summary of prior work" {
		t.Fatalf("summary row was dropped, got %q", out[1].Content)
	}
}

// An already-fitting history is returned untouched.
func TestDeterministicFitNoopWhenUnderBudget(t *testing.T) {
	msgs := fitRows(20)
	out := DeterministicFitWithReserve(t.Context(), fitCfg(), msgs, EstimateMessagesTokens(msgs)+1000, 0)
	if len(out) != len(msgs) {
		t.Fatalf("kept %d of %d rows while under budget", len(out), len(msgs))
	}
}

// Orphaned leading tool rows are stripped: a tool result whose assistant
// tool_call was dropped has nothing to answer, and providers reject that history.
func TestDeterministicFitStripsLeadingToolRows(t *testing.T) {
	msgs := fitRows(100)
	for i := 40; i < 45; i++ {
		msgs[i].Role = string(api.MessageRoleTool)
	}
	out := DeterministicFitWithReserve(t.Context(), fitCfg(), msgs, EstimateMessagesTokens(msgs)/2, 0)
	if len(out) > 0 && out[0].Role == string(api.MessageRoleTool) {
		t.Fatal("fit left a leading tool row")
	}
}

// The floor is a floor, not a target: an impossible budget lands at
// KeepRecentMessages rather than emptying the history.
func TestDeterministicFitFloorsAtKeepRecent(t *testing.T) {
	msgs := fitRows(200)
	out := DeterministicFitWithReserve(t.Context(), fitCfg(), msgs, 1, 0)
	if len(out) == 0 {
		t.Fatal("fit emptied the history")
	}
	if retained := len(out) - countTrimNotices(out); retained != fitCfg().KeepRecentMessages {
		t.Fatalf("impossible budget kept %d rows, want %d", retained, fitCfg().KeepRecentMessages)
	}
}

// Ordinal rows drop to the anchor grid and leave the asked-for token reserve.
func TestDeterministicFitAnchorsToStableOrdinals(t *testing.T) {
	rows := make([]ContextMessage, 0, 200)
	for i := range 200 {
		rows = append(rows, ContextMessage{Ord: int64(i + 7), ID: strconv.Itoa(i), Role: string(api.MessageRoleAssistant), Content: fitDistinctBody(i)})
	}
	perRow := EstimateMessagesTokens(rows[:1])
	budget := EstimateMessagesTokens(rows) - 10*perRow
	first := func(out []ContextMessage) int64 {
		for _, row := range out {
			if row.ID != contextTrimNoticeID {
				return row.Ord
			}
		}
		return 0
	}
	cases := []struct {
		name    string
		reserve int
		want    int64
	}{
		// Ten rows over lands past ordinal 17: the next anchor, 32.
		{"no reserve", 0, 32},
		// The reserve target is ordinal 57, whose nearest anchor is 64.
		{"token reserve", 40 * perRow, 64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := DeterministicFitWithReserve(t.Context(), fitCfg(), rows, budget, tc.reserve)
			if got := first(out); got != tc.want {
				t.Fatalf("first retained ordinal = %d, want %d", got, tc.want)
			}
		})
	}
	// The same ordinal anchor survives a shorter reconstructed slice.
	if got := first(DeterministicFitWithReserve(t.Context(), fitCfg(), rows[5:], EstimateMessagesTokens(rows[5:])-5*perRow, 0)); got != 32 {
		t.Fatalf("anchor moved with the slice: %d", got)
	}
}

func TestDeterministicFitLeavesNoInterleavedOrphan(t *testing.T) {
	var rows []ContextMessage
	for i := range 40 {
		rows = append(rows, ContextMessage{Ord: int64(i + 1), ID: strconv.Itoa(i), Role: string(api.MessageRoleAssistant), Content: fitDistinctBody(i)})
	}
	rows[29].ToolCalls = []api.ToolCall{{ID: "p1"}, {ID: "p2"}}
	rows[30].Role, rows[30].ToolCallID = string(api.MessageRoleTool), "p1"
	rows[31].Role = string(api.MessageRoleSystem)
	rows[32].Role, rows[32].ToolCallID = string(api.MessageRoleTool), "p2"
	perRow := EstimateMessagesTokens(rows[:1])
	cfg := CompactionConfig{KeepRecentMessages: 2}
	out := DeterministicFitWithReserve(t.Context(), cfg, rows, EstimateMessagesTokens(rows)-30*perRow, 0)
	calls := map[string]bool{}
	for _, row := range out {
		for _, call := range row.ToolCalls {
			calls[call.ID] = true
		}
		if row.Role == string(api.MessageRoleTool) && !calls[row.ToolCallID] {
			t.Fatalf("orphan result %s after fit", row.ID)
		}
	}
}

func TestDeterministicFitBlockRoundingStopsAtActiveTurnBoundary(t *testing.T) {
	rows := []ContextMessage{
		{Ord: 2, ID: "turn-1-user", Role: string(api.MessageRoleUser), ContextPinned: true, Content: fitDistinctBody(2), ContextMessageProvenance: ContextMessageProvenance{Origin: api.MessageOriginUser}},
	}
	for ord := int64(14); ord <= 20; ord++ {
		rows = append(rows, ContextMessage{Ord: ord, ID: strconv.FormatInt(ord, 10), Role: string(api.MessageRoleAssistant), Content: fitDistinctBody(int(ord))})
	}
	rows = append(rows, ContextMessage{
		Ord: 21, ID: "turn-2-user", Role: string(api.MessageRoleUser), ContextPinned: true, Content: fitDistinctBody(21),
		ContextMessageProvenance: ContextMessageProvenance{Origin: api.MessageOriginUser},
	})
	for ord := int64(22); ord <= 50; ord++ {
		rows = append(rows, ContextMessage{Ord: ord, ID: strconv.FormatInt(ord, 10), Role: string(api.MessageRoleAssistant), Content: fitDistinctBody(int(ord))})
	}
	perRow := EstimateMessagesTokens(rows[1:2])
	budget := EstimateMessagesTokens(rows) - perRow
	out := DeterministicFitWithReserve(t.Context(), fitCfg(), rows, budget, 4*perRow)
	for _, row := range out {
		if row.Ord == 22 {
			return
		}
	}
	t.Fatalf("block rounding crossed active turn boundary and dropped ord=22: %+v", out)
}

func fitExchangePair(ord int64, bodyLen int) []ContextMessage {
	id := strconv.FormatInt(ord, 10)
	callID := "call-" + id
	content := strings.Repeat("d", bodyLen)
	return []ContextMessage{
		{
			Ord:       ord,
			ID:        "a-" + id,
			Role:      string(api.MessageRoleAssistant),
			Content:   content,
			ToolCalls: []api.ToolCall{{ID: callID, Name: "read"}},
		},
		{
			Ord:        ord + 1,
			ID:         "t-" + id,
			Role:       string(api.MessageRoleTool),
			ToolCallID: callID,
			Content:    content,
		},
	}
}

func assertCompleteToolExchanges(t *testing.T, msgs []ContextMessage) {
	t.Helper()
	calls := make(map[string]bool)
	for _, msg := range msgs {
		for _, call := range msg.ToolCalls {
			calls[call.ID] = true
		}
		if msg.Role == string(api.MessageRoleTool) && msg.ToolCallID != "" && !calls[msg.ToolCallID] {
			t.Fatalf("orphaned tool row %q (call %q) after fit", msg.ID, msg.ToolCallID)
		}
	}
}

func TestDeterministicFitWithReserve_Feasible16MessageCollision(t *testing.T) {
	noticeCost := EstimateMessagesTokens([]ContextMessage{contextTrimNotice(t.Context())})
	cfg := CompactionConfig{ModelContextWindow: 32768, KeepRecentMessages: 16}
	var msgs []ContextMessage
	for i := range 11 {
		msgs = append(msgs, fitExchangePair(int64(1+i*2), 620)...)
	}
	last16Cost := EstimateMessagesTokens(msgs[len(msgs)-16:])
	last14Cost := EstimateMessagesTokens(msgs[len(msgs)-14:])
	last12Cost := EstimateMessagesTokens(msgs[len(msgs)-12:])
	allCost := EstimateMessagesTokens(msgs)

	// 16 messages fit in bodyBudget, all 22 exceed it, and bodyBudget-reserve
	// fits 12 messages (6 whole exchanges) but not 14 or 16.
	bodyBudget := last16Cost + (allCost-last16Cost)/2
	reserveTarget := (last12Cost + last14Cost) / 2
	reserve := bodyBudget - reserveTarget
	maxTokens := bodyBudget + noticeCost
	if allCost <= maxTokens {
		t.Fatalf("fixture sanity: input (%d) must exceed maxTokens (%d)", allCost, maxTokens)
	}

	out := DeterministicFitWithReserve(t.Context(), cfg, msgs, maxTokens, reserve)
	assertCompleteToolExchanges(t, out)
	if got := EstimateMessagesTokens(out); got > maxTokens-reserve {
		t.Fatalf("fit kept %d tokens, want <= %d (maxTokens=%d reserve=%d); KeepRecentMessages/blockCap defeated reserve",
			got, maxTokens-reserve, maxTokens, reserve)
	}
	retained := len(out) - countTrimNotices(out)
	if retained != 12 {
		t.Fatalf("retained %d body messages, want exact 12 (minimal whole exchanges for reserve)", retained)
	}
	if got := EstimateMessagesTokens(msgs[len(msgs)-14:]) + noticeCost; got <= maxTokens-reserve {
		t.Fatalf("fixture sanity: 14 messages (%d) should exceed reserve target %d", got, maxTokens-reserve)
	}
}

func TestDeterministicFitWithReserve_PreservesCheckpointPinnedAndNotice(t *testing.T) {
	noticeCost := EstimateMessagesTokens([]ContextMessage{contextTrimNotice(t.Context())})
	cfg := CompactionConfig{ModelContextWindow: 32768, KeepRecentMessages: 16}
	head := []ContextMessage{
		{ID: "ckpt", Role: string(api.MessageRoleUser), Content: "checkpoint", ContextMessageCompaction: ContextMessageCompaction{CompactionCheckpoint: true}},
		{ID: "sum", Role: string(api.MessageRoleAssistant), Content: strings.Repeat("summary ", 40)},
	}
	pinnedIntent := ContextMessage{
		Ord:           1,
		ID:            "pinned-intent",
		Role:          string(api.MessageRoleUser),
		Content:       strings.Repeat("goal ", 30),
		ContextPinned: true,
		ContextMessageProvenance: ContextMessageProvenance{
			Origin: api.MessageOriginUser,
		},
	}
	var body []ContextMessage
	body = append(body, pinnedIntent)
	for i := range 10 {
		body = append(body, fitExchangePair(int64(2+i*2), 620)...)
	}
	msgs := append(append([]ContextMessage(nil), head...), body...)

	headCost := EstimateMessagesTokens(head)
	pinCost := EstimateMessagesTokens([]ContextMessage{pinnedIntent})
	last16BodyCost := pinCost + EstimateMessagesTokens(body[len(body)-16:])
	last12BodyCost := pinCost + EstimateMessagesTokens(body[len(body)-12:])
	last14BodyCost := pinCost + EstimateMessagesTokens(body[len(body)-14:])
	allBodyCost := EstimateMessagesTokens(body)

	bodyBudget := last16BodyCost + (allBodyCost-last16BodyCost)/2
	reserve := bodyBudget - (last12BodyCost+last14BodyCost)/2
	maxTokens := headCost + noticeCost + bodyBudget
	if got := EstimateMessagesTokens(msgs); got <= maxTokens {
		t.Fatalf("fixture sanity: input (%d) must exceed maxTokens (%d)", got, maxTokens)
	}

	out := DeterministicFitWithReserve(t.Context(), cfg, msgs, maxTokens, reserve)
	assertCompleteToolExchanges(t, out)
	if len(out) < 3 || !out[0].CompactionCheckpoint || out[1].ID != "sum" {
		t.Fatalf("checkpoint head not preserved: %+v", out[:min(3, len(out))])
	}
	foundPin := false
	for _, msg := range out {
		if msg.ID == "pinned-intent" {
			foundPin = true
		}
	}
	if !foundPin {
		t.Fatal("pinned user intent row was evicted")
	}
	if countTrimNotices(out) != 1 {
		t.Fatalf("trim notices = %d, want 1", countTrimNotices(out))
	}
	if got := EstimateMessagesTokens(out); got > maxTokens-reserve {
		t.Fatalf("fit kept %d tokens, want <= %d (maxTokens=%d reserve=%d)",
			got, maxTokens-reserve, maxTokens, reserve)
	}
}

func TestDeterministicFitWithReserve_VariableSizeParallelTools(t *testing.T) {
	noticeCost := EstimateMessagesTokens([]ContextMessage{contextTrimNotice(t.Context())})
	cfg := CompactionConfig{ModelContextWindow: 32768, KeepRecentMessages: 16}
	var msgs []ContextMessage
	ord := int64(1)
	// Mix 2-row and 3-row (parallel tool call) exchanges of varying sizes.
	bodyLens := []int{200, 900, 300, 1200, 400, 1000, 350, 700, 250}
	for i, bl := range bodyLens {
		if i%3 == 1 {
			id := strconv.FormatInt(ord, 10)
			c1, c2 := "call-"+id+"-a", "call-"+id+"-b"
			msgs = append(msgs,
				ContextMessage{Ord: ord, ID: "a-" + id, Role: string(api.MessageRoleAssistant), Content: strings.Repeat("p", bl/2), ToolCalls: []api.ToolCall{{ID: c1, Name: "read"}, {ID: c2, Name: "read"}}},
				ContextMessage{Ord: ord + 1, ID: "t1-" + id, Role: string(api.MessageRoleTool), ToolCallID: c1, Content: strings.Repeat("r", bl)},
				ContextMessage{Ord: ord + 2, ID: "t2-" + id, Role: string(api.MessageRoleTool), ToolCallID: c2, Content: strings.Repeat("r", bl)},
			)
			ord += 3
		} else {
			msgs = append(msgs, fitExchangePair(ord, bl)...)
			ord += 2
		}
	}
	allCost := EstimateMessagesTokens(msgs)
	// Over budget by 100 tokens; derive body budget net of notice.
	maxTokens := allCost - 100
	bodyBudget := maxTokens - noticeCost
	reserve := bodyBudget * 4 / 10
	if allCost <= maxTokens {
		t.Fatalf("fixture sanity: input (%d) must exceed maxTokens (%d)", allCost, maxTokens)
	}

	out := DeterministicFitWithReserve(t.Context(), cfg, msgs, maxTokens, reserve)
	assertCompleteToolExchanges(t, out)
	if got := EstimateMessagesTokens(out); got > maxTokens-reserve {
		t.Fatalf("variable-size fit kept %d tokens, want <= %d", got, maxTokens-reserve)
	}
	// Latest exchange must survive whole.
	lastID := msgs[len(msgs)-1].ID
	if out[len(out)-1].ID != lastID {
		t.Fatalf("latest exchange lost: last=%q want %q", out[len(out)-1].ID, lastID)
	}
}

func TestDeterministicFitWithReserve_InfeasibleReserveDegradesGracefully(t *testing.T) {
	noticeCost := EstimateMessagesTokens([]ContextMessage{contextTrimNotice(t.Context())})
	cfg := CompactionConfig{ModelContextWindow: 32768, KeepRecentMessages: 16}
	opener := ContextMessage{
		Ord:           1,
		ID:            "opener",
		Role:          string(api.MessageRoleUser),
		Content:       strings.Repeat("u", 800),
		ContextPinned: true,
		ContextMessageProvenance: ContextMessageProvenance{
			Origin: api.MessageOriginUser,
		},
	}
	msgs := []ContextMessage{opener}
	for i := range 6 {
		msgs = append(msgs, fitExchangePair(int64(2+i*2), 800)...)
	}
	minSurviving := EstimateMessagesTokens([]ContextMessage{opener}) + EstimateMessagesTokens(msgs[len(msgs)-2:]) + noticeCost
	// Hard budget comfortably fits opener + 3 exchanges, but reserve leaves
	// target below opener + latest exchange (infeasible).
	maxTokens := minSurviving + EstimateMessagesTokens(msgs[len(msgs)-6:len(msgs)-2])
	reserve := maxTokens - minSurviving/2
	if got := EstimateMessagesTokens(msgs); got <= maxTokens {
		t.Fatalf("fixture sanity: input (%d) must exceed maxTokens (%d)", got, maxTokens)
	}

	out := DeterministicFitWithReserve(t.Context(), cfg, msgs, maxTokens, reserve)
	assertCompleteToolExchanges(t, out)
	if got := EstimateMessagesTokens(out); got > maxTokens {
		t.Fatalf("infeasible reserve exceeded hard budget: %d > %d", got, maxTokens)
	}
	hasOpener, hasLast := false, false
	for _, msg := range out {
		if msg.ID == "opener" {
			hasOpener = true
		}
		if msg.ID == msgs[len(msgs)-1].ID {
			hasLast = true
		}
	}
	if !hasOpener || !hasLast {
		t.Fatalf("infeasible reserve lost protected rows: opener=%v last=%v", hasOpener, hasLast)
	}
}

func TestDeterministicFitWithReserve_NoPrematureMovementWhenUnderMaxTokens(t *testing.T) {
	cfg := CompactionConfig{ModelContextWindow: 32768, KeepRecentMessages: 16}
	var msgs []ContextMessage
	for i := range 10 {
		msgs = append(msgs, fitExchangePair(int64(1+i*2), 600)...)
	}
	total := EstimateMessagesTokens(msgs)
	// Fits within maxTokens, even though total > maxTokens - reserve.
	maxTokens := total + 50
	reserve := total / 2

	out := DeterministicFitWithReserve(t.Context(), cfg, msgs, maxTokens, reserve)
	if len(out) != len(msgs) || countTrimNotices(out) != 0 {
		t.Fatalf("premature cut when under maxTokens: got %d msgs (%d notices), want %d (0 notices)",
			len(out), countTrimNotices(out), len(msgs))
	}
}

func TestDeterministicFitWithReserve_NoLowerGridAnchorRounding(t *testing.T) {
	// Equal-cost standalone rows Ord 1..80, KeepRecentMessages=16, no intent boundary.
	// Budget after notice fits 78 rows, reserve is 37 row costs -> minimum drop 2,
	// target 39 (Ord 40, leaving 41 rows), blockCap 64. Nearest anchor Ord 32 (drop 31)
	// would leave 49 rows (short of reserve), while jumping to Ord 64 (drop 63) would
	// leave just 17 rows (gratuitous loss). Must retain exact 41 rows starting at Ord 40.
	noticeCost := EstimateMessagesTokens([]ContextMessage{contextTrimNotice(t.Context())})
	cfg := CompactionConfig{ModelContextWindow: 32768, KeepRecentMessages: 16}
	rows := make([]ContextMessage, 0, 80)
	// Use equal-cost rows larger than noticeCost/2 (~100 tokens each) so
	// 80 rows strictly exceed 78*perRow + noticeCost and trigger fitting.
	rowPrefix := strings.Repeat("x", 300)
	for i := range 80 {
		rows = append(rows, ContextMessage{
			Ord:     int64(i + 1),
			ID:      strconv.Itoa(i + 1),
			Role:    string(api.MessageRoleAssistant),
			Content: rowPrefix + fitDistinctBody(i),
		})
	}
	perRow := EstimateMessagesTokens(rows[:1])
	bodyBudget := 78 * perRow
	reserve := 37 * perRow
	maxTokens := bodyBudget + noticeCost
	if got := EstimateMessagesTokens(rows); got <= maxTokens {
		t.Fatalf("fixture sanity: input (%d) must exceed maxTokens (%d)", got, maxTokens)
	}

	out := DeterministicFitWithReserve(t.Context(), cfg, rows, maxTokens, reserve)
	if got := EstimateMessagesTokens(out); got > maxTokens-reserve {
		t.Fatalf("fit kept %d tokens, want <= %d (lower grid anchor Ord 32 defeated reserve)", got, maxTokens-reserve)
	}
	retained := len(out) - countTrimNotices(out)
	if retained != 41 {
		t.Fatalf("retained %d rows, want exact 41 (neither 49 from Ord 32 nor 17 from Ord 64)", retained)
	}
	firstOrd := int64(0)
	for _, msg := range out {
		if msg.ID != contextTrimNoticeID {
			firstOrd = msg.Ord
			break
		}
	}
	if firstOrd != 40 {
		t.Fatalf("first retained Ord = %d, want 40", firstOrd)
	}
}
