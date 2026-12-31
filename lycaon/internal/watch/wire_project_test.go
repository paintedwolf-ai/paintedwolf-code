package watch

import (
	"errors"
	"slices"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/watchkind"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestWireProjectConditionArgumentSemantics(t *testing.T) {
	// Zero cursor present vs absent across every generated WatchConditionKind,
	// plus positive cursor preservation.
	for _, kind := range wire.AllWatchConditionKindValues() {
		zeroDTO := wire.WatchCondition{Kind: kind, ProcessID: " proc-1 ", Cursor: 0}
		fromZero := ConditionFromWire(zeroDTO)
		if fromZero.Kind != string(kind) {
			t.Fatalf("ConditionFromWire(%q).Kind = %q, want %q", kind, fromZero.Kind, kind)
		}
		if watchkind.Accepts(string(kind), "cursor") {
			if fromZero.Cursor == nil || *fromZero.Cursor != 0 {
				t.Fatalf("ConditionFromWire(%q, cursor=0).Cursor = %v, want non-nil pointer to 0", kind, fromZero.Cursor)
			}
			if fromZero.Handle != "proc-1" || !slices.Equal(fromZero.Handles, []string{"proc-1"}) {
				t.Fatalf("ConditionFromWire(%q) handle/handles = (%q, %v), want (proc-1, [proc-1])", kind, fromZero.Handle, fromZero.Handles)
			}
		} else if fromZero.Cursor != nil {
			t.Fatalf("ConditionFromWire(%q, cursor=0).Cursor = %v, want nil for non-cursor kind", kind, *fromZero.Cursor)
		}
		toZero := ConditionToWire(fromZero)
		if toZero.Kind != kind || toZero.Cursor != 0 {
			t.Fatalf("ConditionToWire(ConditionFromWire(%q, 0)) = (%q, %d), want (%q, 0)", kind, toZero.Kind, toZero.Cursor, kind)
		}

		posDTO := wire.WatchCondition{Kind: kind, Cursor: 42}
		fromPos := ConditionFromWire(posDTO)
		if fromPos.Cursor == nil || *fromPos.Cursor != 42 {
			t.Fatalf("ConditionFromWire(%q, cursor=42).Cursor = %v, want non-nil pointer to 42", kind, fromPos.Cursor)
		}
		if toPos := ConditionToWire(fromPos); toPos.Kind != kind || toPos.Cursor != 42 {
			t.Fatalf("ConditionToWire(ConditionFromWire(%q, 42)) = (%q, %d), want (%q, 42)", kind, toPos.Kind, toPos.Cursor, kind)
		}
	}

	// Typed argument round-trips and whitespace normalization across condition families.
	cal := &wire.WatchCalendarSchedule{Days: []string{"weekdays"}, Times: []string{"09:00"}}
	timerFrom := ConditionFromWire(wire.WatchCondition{
		Kind:         " timer ",
		DelayMs:      int64Ptr(1500),
		At:           " 2026-12-16T09:00:00Z ",
		EveryMinutes: int64Ptr(30),
		Calendar:     cal,
	})
	if timerFrom.Kind != "timer" || timerFrom.DelayMS != 1500 || timerFrom.At != "2026-12-16T09:00:00Z" ||
		timerFrom.EveryMinutes != 30 || timerFrom.Calendar == nil ||
		!slices.Equal(timerFrom.Calendar.Days, []string{"weekdays"}) ||
		!slices.Equal(timerFrom.Calendar.Times, []string{"09:00"}) {
		t.Fatalf("timer ConditionFromWire = %+v", timerFrom)
	}
	timerTo := ConditionToWire(timerFrom)
	if timerTo.Kind != "timer" || timerTo.DelayMs == nil || *timerTo.DelayMs != 1500 || timerTo.At != "2026-12-16T09:00:00Z" ||
		timerTo.EveryMinutes == nil || *timerTo.EveryMinutes != 30 || timerTo.Calendar == nil ||
		!slices.Equal(timerTo.Calendar.Days, []string{"weekdays"}) {
		t.Fatalf("timer ConditionToWire = %+v", timerTo)
	}

	portFrom := ConditionFromWire(wire.WatchCondition{Kind: "port_ready", Host: " 127.0.0.1 ", Port: 8080})
	if portFrom.Host != "127.0.0.1" || portFrom.Port != 8080 {
		t.Fatalf("port_ready ConditionFromWire = %+v", portFrom)
	}
	if portTo := ConditionToWire(portFrom); portTo.Kind != "port_ready" || portTo.Host != "127.0.0.1" || portTo.Port != 8080 {
		t.Fatalf("port_ready ConditionToWire = %+v", portTo)
	}
	if outOfRange := ConditionFromWire(wire.WatchCondition{Kind: "port_ready", Port: 70000}); outOfRange.Port != 0 {
		t.Fatalf("out-of-range port = %d, want 0", outOfRange.Port)
	}

	httpFrom := ConditionFromWire(wire.WatchCondition{Kind: "http_ready", URL: " http://127.0.0.1:8080/health ", Port: 8080})
	if httpFrom.URL != "http://127.0.0.1:8080/health" || httpFrom.Port != 8080 {
		t.Fatalf("http_ready ConditionFromWire = %+v", httpFrom)
	}

	fileFrom := ConditionFromWire(wire.WatchCondition{
		Kind:       "file_change",
		RootID:     " root-1 ",
		Path:       " src/app.ts ",
		Glob:       " **/*.ts ",
		IncludeOwn: true,
	})
	if fileFrom.Root != "root-1" || fileFrom.Path != "src/app.ts" || fileFrom.Glob != "**/*.ts" || !fileFrom.IncludeOwn {
		t.Fatalf("file_change ConditionFromWire = %+v", fileFrom)
	}
	if fileTo := ConditionToWire(fileFrom); fileTo.Kind != "file_change" || fileTo.RootID != "root-1" ||
		fileTo.Path != "src/app.ts" || fileTo.Glob != "**/*.ts" || !fileTo.IncludeOwn {
		t.Fatalf("file_change ConditionToWire = %+v", fileTo)
	}

	gitFrom := ConditionFromWire(wire.WatchCondition{Kind: "git_ref", RootID: " root-1 ", Ref: " refs/heads/main "})
	if gitFrom.Root != "root-1" || gitFrom.Ref != "refs/heads/main" {
		t.Fatalf("git_ref ConditionFromWire = %+v", gitFrom)
	}
	if gitTo := ConditionToWire(gitFrom); gitTo.Kind != "git_ref" || gitTo.RootID != "root-1" || gitTo.Ref != "refs/heads/main" {
		t.Fatalf("git_ref ConditionToWire = %+v", gitTo)
	}
}

func TestWireProjectGateSelectorsAndNilGate(t *testing.T) {
	if got := GateToWire(nil); got != nil {
		t.Fatalf("GateToWire(nil) = %+v, want nil", got)
	}
	if got := GateFromWire(nil); got != nil {
		t.Fatalf("GateFromWire(nil) = %+v, want nil", got)
	}

	for _, kind := range wire.AllWatchGateKindValues() {
		dto := &wire.WatchGate{
			Kind:   kind,
			RootID: " root-1 ",
			Path:   " docs/ ",
			Glob:   " *.md ",
			Ref:    " refs/heads/main ",
		}
		from := GateFromWire(dto)
		if from == nil || from.Kind != string(kind) || from.Root != "root-1" ||
			from.Path != "docs/" || from.Glob != "*.md" || from.Ref != "refs/heads/main" {
			t.Fatalf("GateFromWire(%q) = %+v", kind, from)
		}
		back := GateToWire(from)
		if back == nil || back.Kind != kind || back.RootID != "root-1" ||
			back.Path != "docs/" || back.Glob != "*.md" || back.Ref != "refs/heads/main" {
			t.Fatalf("GateToWire(GateFromWire(%q)) = %+v", kind, back)
		}
	}
}

func TestWatchAdmissionRejectsUnknownAndInappropriateKinds(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	// 1. Live watch condition admission rejects unknown kinds and wait-only watch_match.
	for _, bad := range []string{"", "unknown_kind", "watch_match"} {
		if _, err := parseSingleWatchCondition(t.Context(), "conditions[0]", bad, map[string]any{"kind": bad}, now, now.Add(time.Hour), ToolDeps{}, "sess-1"); err == nil {
			t.Fatalf("parseSingleWatchCondition(%q) succeeded, want rejection", bad)
		}
	}

	// 2. Standing watch condition admission rejects unknown kinds and every non-standing WatchConditionKind.
	for _, bad := range append(wire.AllWatchConditionKindValues(), wire.WatchConditionKind(""), wire.WatchConditionKind("unknown_standing_kind")) {
		if watchkind.Is(string(bad), watchkind.IsStanding) {
			continue
		}
		cond := ConditionFromWire(wire.WatchCondition{Kind: bad})
		_, err := validateStandingCondition("conditions[0]", cond, Authority{}, "UTC", time.UTC, now)
		if err == nil {
			t.Fatalf("validateStandingCondition(%q) succeeded, want rejection", bad)
		}
		var verr *ValidationError
		if !errors.As(err, &verr) {
			t.Fatalf("validateStandingCondition(%q) error = %T (%v), want *ValidationError", bad, err, err)
		}
	}

	// 3. Standing watch gate admission rejects unknown and non-source-backed gate kinds projected via GateFromWire.
	h := newWW07StandingHarness(t, now)
	validTimer := ConditionFromWire(wire.WatchCondition{Kind: "timer", EveryMinutes: int64Ptr(15)})
	for _, badGate := range []wire.WatchGateKind{"", "unknown_gate", "timer", "process_output", "http_ready", "next_worker_done"} {
		in := StandingWatchInput{
			ProjectID:  h.projectID,
			Name:       "gate-check",
			Prompt:     "check gate admission",
			Conditions: []awaitstore.Condition{validTimer},
			Gate:       GateFromWire(&wire.WatchGate{Kind: badGate, RootID: "root-1"}),
		}
		_, err := normalizeStandingInput(t.Context(), h.engine, in, now)
		if err == nil {
			t.Fatalf("normalizeStandingInput(gate=%q) succeeded, want rejection", badGate)
		}
		var verr *ValidationError
		if !errors.As(err, &verr) || verr.Field != "gate.kind" {
			t.Fatalf("normalizeStandingInput(gate=%q) error = %v, want ValidationError on gate.kind", badGate, err)
		}
	}
}

func TestProjectAgentWatchPreservesPerTimerTimeZones(t *testing.T) {
	store, _, _, owner := openTestWatchStore(t)
	ny := awaitstore.Condition{
		Kind:     "timer",
		At:       "2026-12-20T09:00:00",
		TimeZone: "America/New_York",
	}
	tokyo := awaitstore.Condition{
		Kind:     "timer",
		Calendar: &awaitstore.CalendarSpec{Days: []string{"weekdays"}, Times: []string{"18:00"}},
		TimeZone: "Asia/Tokyo",
	}

	firstOrder, err := AgentWatchToWire(t.Context(), store, Registration{
		WatchID:    "w-ny-tokyo",
		Handle:     "watch-1",
		Owner:      owner,
		Conditions: []awaitstore.Condition{ny, tokyo},
		Lifecycle:  Lifecycle{State: StateLive, Revision: 1},
	})
	if err != nil {
		t.Fatalf("project [ny, tokyo]: %v", err)
	}
	wantFirst := "Once at 2026-12-20T09:00:00 (America/New_York) or Weekdays at 18:00 (Asia/Tokyo)"
	if firstOrder.ConditionSummary != wantFirst {
		t.Fatalf("[ny, tokyo] ConditionSummary = %q, want %q", firstOrder.ConditionSummary, wantFirst)
	}

	secondOrder, err := AgentWatchToWire(t.Context(), store, Registration{
		WatchID:    "w-tokyo-ny",
		Handle:     "watch-2",
		Owner:      owner,
		Conditions: []awaitstore.Condition{tokyo, ny},
		Lifecycle:  Lifecycle{State: StateLive, Revision: 1},
	})
	if err != nil {
		t.Fatalf("project [tokyo, ny]: %v", err)
	}
	wantSecond := "Weekdays at 18:00 (Asia/Tokyo) or Once at 2026-12-20T09:00:00 (America/New_York)"
	if secondOrder.ConditionSummary != wantSecond {
		t.Fatalf("[tokyo, ny] ConditionSummary = %q, want %q", secondOrder.ConditionSummary, wantSecond)
	}

	shared := SummarizeConditions([]awaitstore.Condition{{Kind: "timer", At: "2026-12-20T09:00:00"}}, "Europe/London")
	if shared != "Once at 2026-12-20T09:00:00 (Europe/London)" {
		t.Fatalf("shared standing timezone summary = %q, want Europe/London fallback", shared)
	}
}

func TestSummarizeProcessOutputUsesHandle(t *testing.T) {
	alpha := SummarizeConditions([]awaitstore.Condition{{Kind: "process_output", Handle: "cmd-alpha"}}, "")
	beta := SummarizeConditions([]awaitstore.Condition{{Kind: "process_output", Handle: "cmd-beta"}}, "")
	if alpha != "When command cmd-alpha writes output" {
		t.Fatalf("alpha summary = %q, want When command cmd-alpha writes output", alpha)
	}
	if beta != "When command cmd-beta writes output" {
		t.Fatalf("beta summary = %q, want When command cmd-beta writes output", beta)
	}
	fallback := SummarizeConditions([]awaitstore.Condition{{Kind: "process_output", Handles: []string{"cmd-legacy"}}}, "")
	if fallback != "When command cmd-legacy writes output" {
		t.Fatalf("handles fallback summary = %q, want When command cmd-legacy writes output", fallback)
	}
}

func int64Ptr(v int64) *int64 { return &v }
