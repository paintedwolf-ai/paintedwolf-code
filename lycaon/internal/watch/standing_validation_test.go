package watch_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/watch"
)

// TestStandingWatchCreateRefusesEachInvalidField mutates one valid standing
// watch input per case and checks Create refuses it with the condition code on
// the field that is wrong.
func TestStandingWatchCreateRefusesEachInvalidField(t *testing.T) {
	h := newStandingHarness(t, time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	h.targetMissing["ghost-chat"] = true
	intp := func(v int) *int { return &v }
	floatp := func(v float64) *float64 { return &v }
	gitRef := awaitstore.Condition{Kind: "git_ref", Root: "repo", Ref: "refs/heads/main"}
	timer := func(c awaitstore.Condition) []awaitstore.Condition {
		c.Kind = "timer"
		return []awaitstore.Condition{c}
	}
	calendar := func(days, times []string) []awaitstore.Condition {
		return timer(awaitstore.Condition{Calendar: &awaitstore.CalendarSpec{Days: days, Times: times}})
	}
	cases := []struct {
		field  string
		mutate func(*watch.StandingWatchInput)
	}{
		{"project_id", func(in *watch.StandingWatchInput) { in.ProjectID = " " }},
		{"name", func(in *watch.StandingWatchInput) { in.Name = "" }},
		{"prompt", func(in *watch.StandingWatchInput) { in.Prompt = "" }},
		{"conditions", func(in *watch.StandingWatchInput) { in.Conditions = nil }},
		{"time_zone", func(in *watch.StandingWatchInput) { in.TimeZone = "Nowhere/Invalid" }},
		{"gate", func(in *watch.StandingWatchInput) { in.Gate = &gitRef }},
		{"gate.kind", func(in *watch.StandingWatchInput) {
			in.Conditions = timer(awaitstore.Condition{EveryMinutes: 60})
			in.Gate = &awaitstore.Condition{Kind: "timer", EveryMinutes: 60}
		}},
		{"min_gap_minutes", func(in *watch.StandingWatchInput) { in.MinGapMinutes = intp(1) }},
		{"target.session_id", func(in *watch.StandingWatchInput) {
			in.Target = &watch.StandingTarget{Kind: "new_chat", SessionID: "chat-1"}
		}},
		{"target.session_id", func(in *watch.StandingWatchInput) { in.Target = &watch.StandingTarget{Kind: "existing_chat"} }},
		{"target.session_id", func(in *watch.StandingWatchInput) {
			in.Target = &watch.StandingTarget{Kind: "existing_chat", SessionID: "ghost-chat"}
		}},
		{"target.kind", func(in *watch.StandingWatchInput) { in.Target = &watch.StandingTarget{Kind: "elsewhere"} }},
		{"run_spend_limit_usd", func(in *watch.StandingWatchInput) { in.RunSpendLimitUSD = floatp(0.01) }},
		{"daily_run_cap", func(in *watch.StandingWatchInput) { in.DailyRunCap = intp(0) }},
		{"conditions[0].delay_ms", func(in *watch.StandingWatchInput) { in.Conditions = timer(awaitstore.Condition{DelayMS: 1000}) }},
		{"conditions[0]", func(in *watch.StandingWatchInput) { in.Conditions = timer(awaitstore.Condition{}) }},
		{"conditions[0].every_minutes", func(in *watch.StandingWatchInput) { in.Conditions = timer(awaitstore.Condition{EveryMinutes: 1}) }},
		{"conditions[0].time_zone", func(in *watch.StandingWatchInput) {
			in.Conditions = timer(awaitstore.Condition{At: "2030-01-01T09:00", TimeZone: "Nowhere/Invalid"})
		}},
		{"conditions[0].at", func(in *watch.StandingWatchInput) { in.Conditions = timer(awaitstore.Condition{At: "soon"}) }},
		{"conditions[0].at", func(in *watch.StandingWatchInput) {
			in.Conditions = timer(awaitstore.Condition{At: "2000-01-01T09:00"})
		}},
		{"conditions[0].root", func(in *watch.StandingWatchInput) { in.Conditions[0].Root = "" }},
		{"conditions[0].root", func(in *watch.StandingWatchInput) {
			in.Conditions[0].Root = "elsewhere"
		}},
		{"conditions[0].ref", func(in *watch.StandingWatchInput) { in.Conditions[0].Ref = "main" }},
		{"conditions[0].include_own", func(in *watch.StandingWatchInput) {
			in.Conditions = []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "watched.txt", IncludeOwn: true}}
		}},
		{"conditions[0].path", func(in *watch.StandingWatchInput) {
			in.Conditions = []awaitstore.Condition{{Kind: "file_change", Root: "repo"}}
		}},
		{"conditions[0].path", func(in *watch.StandingWatchInput) {
			in.Conditions = []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "../outside"}}
		}},
		{"conditions[0].root", func(in *watch.StandingWatchInput) {
			in.Conditions = []awaitstore.Condition{{Kind: "file_change", Root: "elsewhere", Path: "watched.txt"}}
		}},
		{"conditions[0].glob", func(in *watch.StandingWatchInput) {
			in.Conditions = []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "watched.txt", Glob: strings.Repeat("*", 257)}}
		}},
		{"conditions[0].kind", func(in *watch.StandingWatchInput) {
			in.Conditions = []awaitstore.Condition{{Kind: "process_done", Handles: []string{"cmd-1"}}}
		}},
		{"conditions[0].calendar.days", func(in *watch.StandingWatchInput) { in.Conditions = calendar(nil, []string{"09:00"}) }},
		{"conditions[0].calendar.times", func(in *watch.StandingWatchInput) { in.Conditions = calendar([]string{"monday"}, nil) }},
		{"conditions[0].calendar.days", func(in *watch.StandingWatchInput) {
			in.Conditions = calendar([]string{"someday"}, []string{"09:00"})
		}},
		{"conditions[0].calendar.days", func(in *watch.StandingWatchInput) {
			in.Conditions = calendar([]string{"every_day", "monday"}, []string{"09:00"})
		}},
		{"conditions[0].calendar.times", func(in *watch.StandingWatchInput) {
			in.Conditions = calendar([]string{"monday"}, []string{"25:00"})
		}},
	}
	for _, tc := range cases {
		in := watch.StandingWatchInput{
			ProjectID: h.projectID, Name: "Nightly check", Prompt: "Check the branch.",
			Conditions: []awaitstore.Condition{gitRef},
		}
		tc.mutate(&in)
		_, err := h.engine.Create(t.Context(), h.ownerID, in)
		var invalid *watch.ValidationError
		if !errors.As(err, &invalid) || invalid.Code != policycode.WatchConditionInvalid || invalid.Field != tc.field {
			t.Fatalf("create with invalid %s: err = %v", tc.field, err)
		}
	}

	valid := watch.StandingWatchInput{ProjectID: h.projectID, Name: "Nightly check", Prompt: "Check the branch.", Conditions: []awaitstore.Condition{gitRef}}
	_, err := h.engine.Create(t.Context(), " ", valid)
	var owner *watch.ValidationError
	if !errors.As(err, &owner) || owner.Code != policycode.WatchConditionInvalid || owner.Field != "owner_person_id" {
		t.Fatalf("create without owner: err = %v", err)
	}
	_, _, err = h.engine.KeepAgentWatch(t.Context(), " ", "chat-1", "watch#1", valid, 0)
	if !errors.As(err, &owner) || owner.Code != policycode.WatchConditionInvalid || owner.Field != "owner_person_id" {
		t.Fatalf("keep without owner: err = %v", err)
	}
}

// TestRegisterRefusesInvalidOwnerDeliveryAndConditions checks the code and
// field Register refuses each malformed request with.
func TestRegisterRefusesInvalidOwnerDeliveryAndConditions(t *testing.T) {
	h := newStandingHarness(t, time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	chat := watch.ScopeOwner(h.projectID, "chat-1", "")
	timer := []awaitstore.Condition{{Kind: "timer", DelayMS: 60_000}}
	for _, tc := range []struct {
		req   watch.RegisterRequest
		code  policycode.Code
		field string
	}{
		{watch.RegisterRequest{Owner: watch.Owner{ProjectID: h.projectID}, Conditions: timer}, policycode.WatchConditionInvalid, "owner"},
		{watch.RegisterRequest{Owner: chat, Delivery: "broadcast", Conditions: timer}, policycode.WatchConditionInvalid, "delivery"},
		{watch.RegisterRequest{Owner: watch.ScopeOwner(h.projectID, "chat-1", "job-1"), Delivery: watch.DeliveryWake, Conditions: timer}, policycode.WatchWakeNotAllowed, "delivery"},
		{watch.RegisterRequest{Owner: chat, Delivery: watch.DeliveryWake, Standing: &watch.StandingDraft{Name: "Draft", Prompt: "Check."}, Conditions: timer}, policycode.WatchDraftInvalid, "delivery"},
		{watch.RegisterRequest{Owner: chat}, policycode.WatchConditionInvalid, "conditions"},
	} {
		_, err := h.store.Register(t.Context(), tc.req)
		var invalid *watch.ValidationError
		if !errors.As(err, &invalid) || invalid.Code != tc.code || invalid.Field != tc.field {
			t.Fatalf("register %+v: err = %v want %s on %s", tc.req, err, tc.code, tc.field)
		}
	}
}

// TestWatchToolRefusesBadExpiryAndUngrantedLoopback checks the code the watch
// tool returns for malformed expiries and for loopback probes without a grant.
func TestWatchToolRefusesBadExpiryAndUngrantedLoopback(t *testing.T) {
	h := newStandingHarness(t, time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	timer := []any{map[string]any{"kind": "timer", "delay_ms": float64(60_000)}}
	for i, tc := range []struct {
		args map[string]any
		want policycode.Code
	}{
		{map[string]any{"conditions": timer, "expires_at": 5}, policycode.WatchExpiryInvalid},
		{map[string]any{"conditions": timer, "expires_at": "tomorrow"}, policycode.WatchExpiryInvalid},
		{map[string]any{"conditions": []any{map[string]any{"kind": "port_ready", "port": float64(8080)}}}, policycode.SandboxTryLoopbackConnect},
		{map[string]any{"conditions": []any{map[string]any{"kind": "http_ready", "url": "http://127.0.0.1:8080/health"}}}, policycode.SandboxTryLoopbackConnect},
	} {
		_, err := h.execTool(t.Context(), "watch", tc.args, "watch-refusal-"+strconv.Itoa(i))
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != tc.want {
			t.Fatalf("watch %v: err = %v want %s", tc.args, err, tc.want)
		}
	}
}

func TestCalendarTimesRejectSignedDigitsAcrossParsers(t *testing.T) {
	h := newStandingHarness(t, time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	// Signed digits (+9:00, -0:00, 09:+5, 09:-0) test the signed-digit guard;
	// 9:00, 24:00, and 12:60 are shape/range controls.
	invalid := []string{"+9:00", "-0:00", "09:+5", "09:-0", "9:00", "24:00", "12:60"}
	for i, tm := range invalid {
		t.Run(tm+"/standing_create", func(t *testing.T) {
			in := watch.StandingWatchInput{
				ProjectID: h.projectID,
				Name:      "Calendar check",
				Prompt:    "Check status.",
				Conditions: []awaitstore.Condition{{
					Kind:     "timer",
					Calendar: &awaitstore.CalendarSpec{Days: []string{"every_day"}, Times: []string{tm}},
				}},
			}
			_, err := h.engine.Create(t.Context(), h.ownerID, in)
			var invalidErr *watch.ValidationError
			if !errors.As(err, &invalidErr) || invalidErr.Code != policycode.WatchConditionInvalid || invalidErr.Field != "conditions[0].calendar.times" {
				t.Fatalf("standing Create(%q): err = %v, want WatchConditionInvalid on conditions[0].calendar.times", tm, err)
			}
		})

		t.Run(tm+"/watch_tool", func(t *testing.T) {
			args := map[string]any{
				"conditions": []any{map[string]any{
					"kind": "timer",
					"calendar": map[string]any{
						"days":  []any{"every_day"},
						"times": []any{tm},
					},
				}},
			}
			_, err := h.execTool(t.Context(), "watch", args, "watch-cal-invalid-"+strconv.Itoa(i))
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != policycode.WatchConditionInvalid {
				t.Fatalf("watch tool(%q): err = %v, want WatchConditionInvalid", tm, err)
			}
		})
	}

	valid := watch.StandingWatchInput{
		ProjectID: h.projectID,
		Name:      "Calendar check",
		Prompt:    "Check status.",
		Conditions: []awaitstore.Condition{{
			Kind:     "timer",
			Calendar: &awaitstore.CalendarSpec{Days: []string{"every_day"}, Times: []string{"00:00", "09:05", "23:59"}},
		}},
	}
	if _, err := h.engine.Create(t.Context(), h.ownerID, valid); err != nil {
		t.Fatalf("standing Create(valid times): unexpected err = %v", err)
	}
}
