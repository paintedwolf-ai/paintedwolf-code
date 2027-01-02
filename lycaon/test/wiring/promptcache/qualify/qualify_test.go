package qualify

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// cellShape is a synthetic coordinator session: a large cached standing
// prefix, an append-only history whose newest stable block carries the
// history marker, and a volatile tail every send replaces.
type cellShape struct {
	route      string
	steps      int
	window     int
	tailChars  int
	tools      []string
	toolChars  int
	mutateBody func(step int, body map[string]any)
	mutateSum  func(s map[string]any)
	// mutateExchange edits an exchange record after its causal order is set.
	mutateExchange func(step int, ex map[string]any)
}

const (
	fixtureCellDirect    = "fixture/32k_auto/direct_claude"
	fixtureCellAutomatic = "fixture/32k_auto/automatic_prefix"
)

func defaultShape(route string) cellShape {
	return cellShape{route: route, steps: 20, window: 32768, tailChars: 800, tools: []string{"alpha", "beta", "gamma"}, toolChars: 400}
}

func filler(tag string, n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "%s %04d. ", tag, i)
	}
	return b.String()[:n]
}

func textBlock(text string, marker map[string]any) map[string]any {
	b := map[string]any{"type": "text", "text": text}
	if marker != nil {
		b["cache_control"] = marker
	}
	return b
}

func anthropicBody(shape cellShape, step int) map[string]any {
	var tools []any
	for i, name := range shape.tools {
		chars := shape.toolChars
		if i == 0 {
			// The first tool alone exceeds the provider minimum, so a later
			// reorder leaves a cacheable shared prefix.
			chars = 9000
		}
		tools = append(tools, map[string]any{"name": name, "description": filler(name, chars), "input_schema": map[string]any{"type": "object"}})
	}
	history := map[string]any{"type": "ephemeral"}
	msgs := []any{}
	userBlocks := []any{textBlock("Inspect the fixture modules.", nil)}
	for i := 1; i < step; i++ {
		msgs = append(msgs, map[string]any{"role": "user", "content": userBlocks})
		msgs = append(msgs, map[string]any{"role": "assistant", "content": []any{textBlock(filler(fmt.Sprintf("reply %d", i), 300), nil)}})
		userBlocks = []any{textBlock(filler(fmt.Sprintf("result %d", i), 600), nil)}
	}
	userBlocks[len(userBlocks)-1].(map[string]any)["cache_control"] = history
	userBlocks = append(userBlocks, textBlock(filler(fmt.Sprintf("state %d", step), shape.tailChars), nil))
	msgs = append(msgs, map[string]any{"role": "user", "content": userBlocks})
	return map[string]any{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 1024,
		"tools":      tools,
		"system":     []any{textBlock(filler("standing", 14000), map[string]any{"type": "ephemeral", "ttl": "1h"})},
		"messages":   msgs,
	}
}

func openAIBody(shape cellShape, step int) map[string]any {
	var tools []any
	for i, name := range shape.tools {
		chars := shape.toolChars
		if i == 0 {
			chars = 9000
		}
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": name, "description": filler(name, chars), "parameters": map[string]any{"type": "object"}}})
	}
	msgs := []any{map[string]any{"role": "system", "content": filler("standing", 14000)}, map[string]any{"role": "user", "content": "Inspect the fixture modules."}}
	for i := 1; i < step; i++ {
		msgs = append(msgs, map[string]any{"role": "assistant", "content": filler(fmt.Sprintf("reply %d", i), 300)})
		msgs = append(msgs, map[string]any{"role": "user", "content": filler(fmt.Sprintf("result %d", i), 600)})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": filler(fmt.Sprintf("state %d", step), shape.tailChars)})
	return map[string]any{"model": "gpt-5.4", "tools": tools, "messages": msgs}
}

func writeCapture(t *testing.T, dir string, shape cellShape) string {
	t.Helper()
	cell, path, model := fixtureCellDirect, "/v1/messages", "claude-sonnet-4-6"
	if shape.route == routeAutomatic {
		cell, path, model = fixtureCellAutomatic, "/v1/chat/completions", "gpt-5.4"
	}
	routeID := "fixture-" + shape.route
	var lines []string
	for step := 1; step <= shape.steps; step++ {
		var body map[string]any
		if shape.route == routeAutomatic {
			body = openAIBody(shape, step)
		} else {
			body = anthropicBody(shape, step)
		}
		if shape.mutateBody != nil {
			shape.mutateBody(step, body)
		}
		raw, err := json.Marshal(body)
		testutil.FailErr(t, "json.Marshal failed", err)
		ex := map[string]any{
			"sequence": step, "method": "POST", "path": path, "route": "POST " + path, "route_id": routeID, "model": model,
			"producer": "coordinator", "session_id": "s1", "step_index": step, "host": "loopback",
			"headers": map[string][]string{}, "raw_body": json.RawMessage(raw), "status_code": 200,
			"sent_after_responses": step - 1, "response_rank": step,
		}
		if shape.mutateExchange != nil {
			shape.mutateExchange(step, ex)
		}
		rec := map[string]any{"record_type": "exchange", "exchange": ex}
		line, _ := json.Marshal(rec)
		lines = append(lines, string(line))
	}
	sum := map[string]any{
		"cell_id": cell, "workload": "fixture", "window_mode": "32k_auto", "window_tokens": shape.window,
		"route": shape.route, "route_id": routeID, "model": model, "decider_mode": "fixture", "outcome": "complete",
		"total_exchanges": shape.steps, "coordinator_calls": shape.steps,
		"completion":                  map[string]any{"files_read": shape.steps},
		"observed_compaction_windows": []int{shape.window},
	}
	if shape.mutateSum != nil {
		shape.mutateSum(sum)
	}
	line, _ := json.Marshal(map[string]any{"record_type": "summary", "summary": sum})
	lines = append(lines, string(line))
	name := strings.ReplaceAll(cell, "/", "__") + ".jsonl"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	return name
}

// suite writes base and candidate directories for both routes.
func suite(t *testing.T, base, cand map[string]cellShape) (string, string) {
	t.Helper()
	root := t.TempDir()
	bd, cd := filepath.Join(root, "base"), filepath.Join(root, "candidate")
	for _, d := range []string{bd, cd} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			testutil.FailErr(t, "create directory", err)
		}
	}
	for _, route := range []string{routeExplicit, routeAutomatic} {
		b, ok := base[route]
		if !ok {
			b = defaultShape(route)
		}
		c, ok := cand[route]
		if !ok {
			c = defaultShape(route)
		}
		writeCapture(t, bd, b)
		writeCapture(t, cd, c)
	}
	return bd, cd
}

func failuresMatching(rep Report, check Check) []Failure {
	var out []Failure
	for _, f := range rep.Failures {
		if f.Check == check {
			out = append(out, f)
		}
	}
	return out
}

func mustRun(t *testing.T, bd, cd, nd string) Report {
	t.Helper()
	rep, err := Run(bd, cd, nd)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return rep
}

func TestRunAcceptsWellPlacedCandidateEqualToBase(t *testing.T) {
	bd, cd := suite(t, nil, nil)
	rep := mustRun(t, bd, cd, "")
	if !rep.Passed {
		t.Fatalf("well-placed fixture rejected: %v", rep.Failures)
	}
	if rep.BaseTotal != rep.CandidateTotal {
		t.Fatalf("identical captures cost %s versus %s", rep.BaseTotal, rep.CandidateTotal)
	}
	for _, d := range []Distribution{rep.Efficiency, rep.BaseEfficiency} {
		if d.Steps == 0 || d.Min != 1 {
			t.Fatalf("well-placed fixture efficiency = %+v, want every step at its ideal", d)
		}
	}
}

// Each mutation breaks one declared property of a well-placed candidate and
// must fail the check that owns that property.
func TestRunMutationControlsFailTheirOwnCheck(t *testing.T) {
	cases := []struct {
		name  string
		base  map[string]cellShape
		cand  map[string]cellShape
		wants []Check
		// allow lists checks a cost side effect of the mutation may also fail.
		allow []Check
	}{
		{
			name: "dropped history marker reads less than its ideal",
			cand: map[string]cellShape{routeExplicit: func() cellShape {
				s := defaultShape(routeExplicit)
				s.mutateBody = func(step int, body map[string]any) {
					if step == 3 {
						for _, m := range body["messages"].([]any) {
							for _, b := range m.(map[string]any)["content"].([]any) {
								delete(b.(map[string]any), "cache_control")
							}
						}
					}
				}
				return s
			}()},
			wants: []Check{checkReuse},
			allow: []Check{checkCell, checkSuite},
		},
		{
			name: "reordered earlier tool reads less than its ideal",
			cand: map[string]cellShape{routeExplicit: func() cellShape {
				s := defaultShape(routeExplicit)
				s.mutateBody = func(step int, body map[string]any) {
					if step >= 10 {
						tools := body["tools"].([]any)
						tools[1], tools[2] = tools[2], tools[1]
					}
				}
				return s
			}()},
			wants: []Check{checkReuse},
			allow: []Check{checkCell, checkSuite},
		},
		{
			name: "marker on the volatile tail",
			cand: map[string]cellShape{routeExplicit: func() cellShape {
				s := defaultShape(routeExplicit)
				s.mutateBody = func(step int, body map[string]any) {
					if step == 5 {
						msgs := body["messages"].([]any)
						blocks := msgs[len(msgs)-1].(map[string]any)["content"].([]any)
						blocks[len(blocks)-1].(map[string]any)["cache_control"] = map[string]any{"type": "ephemeral"}
					}
				}
				return s
			}()},
			wants: []Check{checkTail},
			allow: []Check{checkSuite},
		},
		{
			name: "request-level marker",
			cand: map[string]cellShape{routeExplicit: func() cellShape {
				s := defaultShape(routeExplicit)
				s.mutateBody = func(step int, body map[string]any) {
					if step == 5 {
						body["cache_control"] = map[string]any{"type": "ephemeral"}
					}
				}
				return s
			}()},
			wants: []Check{checkRequestMarker},
			allow: []Check{checkCell, checkSuite},
		},
		{
			name: "input beyond the declared window",
			base: map[string]cellShape{routeAutomatic: func() cellShape {
				s := defaultShape(routeAutomatic)
				s.window = 4096
				return s
			}()},
			cand: map[string]cellShape{routeAutomatic: func() cellShape {
				s := defaultShape(routeAutomatic)
				s.window = 4096
				return s
			}()},
			wants: []Check{checkInput},
		},
		{
			name: "one cell costs more than its limit while the suite saves",
			base: map[string]cellShape{routeAutomatic: func() cellShape {
				s := defaultShape(routeAutomatic)
				s.tailChars = 16000
				return s
			}()},
			cand: map[string]cellShape{routeExplicit: func() cellShape {
				s := defaultShape(routeExplicit)
				s.tailChars = 2400
				return s
			}()},
			wants: []Check{checkCell},
		},
		{
			name: "every cell slightly costlier stays within its limit but loses the suite floor",
			cand: map[string]cellShape{
				routeExplicit: func() cellShape {
					s := defaultShape(routeExplicit)
					s.tailChars = 840
					return s
				}(),
				routeAutomatic: func() cellShape {
					s := defaultShape(routeAutomatic)
					s.tailChars = 840
					return s
				}(),
			},
			wants: []Check{checkSuite},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bd, cd := suite(t, tc.base, tc.cand)
			rep := mustRun(t, bd, cd, "")
			if rep.Passed {
				t.Fatal("mutated candidate passed")
			}
			for _, check := range tc.wants {
				if len(failuresMatching(rep, check)) == 0 {
					t.Fatalf("missing %s failure: %v", check, rep.Failures)
				}
			}
			for _, f := range rep.Failures {
				if !slices.Contains(tc.wants, f.Check) && !slices.Contains(tc.allow, f.Check) {
					t.Fatalf("unexpected %s failure: %s", f.Check, f.Detail)
				}
			}
		})
	}
}

func TestRunRequiresNegativesToBeRejected(t *testing.T) {
	bd, cd := suite(t, nil, nil)
	nd := filepath.Join(filepath.Dir(cd), "negative")
	if err := os.MkdirAll(nd, 0o700); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	accepted := defaultShape(routeExplicit)
	accepted.mutateBody = func(step int, body map[string]any) { body["max_tokens"] = 2048 }
	writeCapture(t, nd, accepted)
	rep := mustRun(t, bd, cd, nd)
	if len(failuresMatching(rep, checkNegative)) != 1 {
		t.Fatalf("an acceptable negative must fail the run, failures: %v", rep.Failures)
	}

	rejected := defaultShape(routeExplicit)
	rejected.mutateBody = func(step int, body map[string]any) {
		if step == 5 {
			body["cache_control"] = map[string]any{"type": "ephemeral"}
		}
	}
	writeCapture(t, nd, rejected)
	rep = mustRun(t, bd, cd, nd)
	if !rep.Passed || len(rep.Negatives) != 1 || !rep.Negatives[0].Rejected {
		t.Fatalf("a violating negative must be rejected: passed=%v negatives=%+v failures=%v", rep.Passed, rep.Negatives, rep.Failures)
	}

	identical, err := os.ReadFile(filepath.Join(cd, strings.ReplaceAll(fixtureCellDirect, "/", "__")+".jsonl"))
	testutil.FailErr(t, "read file", err)
	if err := os.WriteFile(filepath.Join(nd, strings.ReplaceAll(fixtureCellDirect, "/", "__")+".jsonl"), identical, 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if _, err := Run(bd, cd, nd); err == nil {
		t.Fatal("a negative identical to its candidate must be refused")
	}
}

func TestRunRejectsIncomparableCells(t *testing.T) {
	cand := defaultShape(routeAutomatic)
	cand.mutateSum = func(s map[string]any) { s["completion"] = map[string]any{"files_read": 1} }
	bd, cd := suite(t, nil, map[string]cellShape{routeAutomatic: cand})
	rep := mustRun(t, bd, cd, "")
	if len(failuresMatching(rep, checkComparable)) != 1 {
		t.Fatalf("different verified work must be incomparable, failures: %v", rep.Failures)
	}
}

// A reference recorded under a larger window than its cell declares, or one
// that does not record its window, cannot qualify a candidate.
func TestRunRejectsCellsRecordedUnderAnotherWindow(t *testing.T) {
	mislabeled := defaultShape(routeAutomatic)
	mislabeled.mutateSum = func(s map[string]any) { s["observed_compaction_windows"] = []int{mislabeled.window * 2} }
	bd, cd := suite(t, map[string]cellShape{routeAutomatic: mislabeled}, nil)
	rep := mustRun(t, bd, cd, "")
	if len(failuresMatching(rep, checkWindowBounds)) != 1 {
		t.Fatalf("a mislabeled base must be refused, failures: %v", rep.Failures)
	}

	unrecorded := defaultShape(routeExplicit)
	unrecorded.mutateSum = func(s map[string]any) { delete(s, "observed_compaction_windows") }
	bd, cd = suite(t, nil, map[string]cellShape{routeExplicit: unrecorded})
	rep = mustRun(t, bd, cd, "")
	if len(failuresMatching(rep, checkWindowMissing)) != 1 {
		t.Fatalf("a capture without its window must be refused, failures: %v", rep.Failures)
	}
}

func TestReusableTokensFollowsDocumentedRules(t *testing.T) {
	sched, err := Tariff()
	testutil.FailErr(t, "Tariff failed", err)
	auto, err := Profile(routeAutomatic, "gpt-5.4", sched)
	testutil.FailErr(t, "Profile failed", err)
	explicit, err := Profile(routeExplicit, "claude-sonnet-4-6", sched)
	testutil.FailErr(t, "Profile failed", err)
	counter := Counter()
	pos := func(key string, tokens int, legal bool) position {
		return position{key: key, framing: "f", tokens: tokens, legal: legal}
	}
	block := auto.Residency.BlockSizeTokens
	minimum := explicit.Bounds.MinEligible

	// Above the documented minimum, reuse is floored to whole blocks.
	blocks := auto.Bounds.MinEligible/block + 2
	prior := []position{pos("a", blocks*block+5, true), pos("b", 50, true)}
	cur := []position{pos("a", blocks*block+5, true), pos("c", 50, true)}
	if got := reusableTokens(auto, prior, cur, counter); got != blocks*block {
		t.Fatalf("automatic reuse = %d, want whole blocks %d", got, blocks*block)
	}

	prior = []position{pos("a", minimum, true), pos("b", 100, false), pos("c", 10, true)}
	cur = []position{pos("a", minimum, true), pos("b", 100, false), pos("d", 10, true)}
	if got := reusableTokens(explicit, prior, cur, counter); got != minimum {
		t.Fatalf("explicit reuse = %d, want the last legal shared boundary %d", got, minimum)
	}

	prior = []position{pos("a", minimum-1, true)}
	cur = []position{pos("a", minimum-1, true), pos("x", 10, true)}
	if got := reusableTokens(explicit, prior, cur, counter); got != 0 {
		t.Fatalf("reuse below the provider minimum = %d, want 0", got)
	}
}

func TestRunRefusesCapturesWithoutCausalOrder(t *testing.T) {
	for name, mutate := range map[string]func(step int, ex map[string]any){
		"missing": func(step int, ex map[string]any) { delete(ex, "response_rank") },
		"finished before arrival": func(step int, ex map[string]any) {
			if step == 2 {
				ex["sent_after_responses"] = 2
			}
		},
		"duplicate rank": func(step int, ex map[string]any) {
			if step == 3 {
				ex["response_rank"] = 2
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			shape := defaultShape(routeAutomatic)
			shape.mutateExchange = mutate
			bd, cd := suite(t, nil, map[string]cellShape{routeAutomatic: shape})
			rep := mustRun(t, bd, cd, "")
			if rep.Passed || len(failuresMatching(rep, checkCandidateIntegrity)) == 0 {
				t.Fatalf("capture with broken causal order accepted: %v", rep.Failures)
			}
		})
	}
}

// Two workers fork from one parent and run at once. Whether the second reads
// the first's prefix depends only on whether the first's response had finished
// when the second arrived.
func TestReplayReadsOnlyPrefixesFinishedBeforeArrival(t *testing.T) {
	sched, err := Tariff()
	testutil.FailErr(t, "Tariff failed", err)
	profile, err := Profile(routeAutomatic, "gpt-5.4", sched)
	testutil.FailErr(t, "Profile failed", err)
	parent := []any{map[string]any{"role": "system", "content": filler("standing", 14000)}}
	first := append(append([]any(nil), parent...), map[string]any{"role": "user", "content": filler("shared brief", 9000)})
	second := append(append([]any(nil), first...), map[string]any{"role": "user", "content": filler("second worker", 2000)})
	body := func(msgs []any) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"model": "gpt-5.4", "messages": msgs})
		testutil.FailErr(t, "json.Marshal failed", err)
		return raw
	}
	capture := func(secondSentAfter int) Capture {
		ints := func(n int) *int { return &n }
		ex := func(seq int, sess string, msgs []any, after, rank int) Exchange {
			return Exchange{Sequence: seq, Method: "POST", Path: "/v1/chat/completions", Route: "POST /v1/chat/completions",
				RouteID: "fixture-route", Model: "gpt-5.4", Producer: "worker", SessionID: sess, StepIndex: 1, Host: "loopback",
				Headers: map[string][]string{}, RawBody: body(msgs), StatusCode: 200,
				SentAfterResponses: ints(after), ResponseRank: ints(rank)}
		}
		return Capture{
			Summary: Summary{CellID: "fixture/concurrent", Route: routeAutomatic, RouteID: "fixture-route", Model: "gpt-5.4"},
			Exchanges: []Exchange{
				ex(1, "parent", parent, 0, 1),
				ex(2, "worker-a", first, 1, 2),
				ex(3, "worker-b", second, secondSentAfter, 3),
			},
		}
	}
	replay := func(c Capture) Step {
		side, err := Replay(c, profile, Counter(), "fixture")
		if err != nil || len(side.Integrity) > 0 || len(side.Steps) != 3 {
			t.Fatalf("replay: %v %v %d steps", err, side.Integrity, len(side.Steps))
		}
		return side.Steps[2]
	}
	concurrent, ordered := replay(capture(1)), replay(capture(2))
	if concurrent.Read == 0 || concurrent.Read >= ordered.Read {
		t.Fatalf("concurrent sibling read %d, ordered sibling read %d; want only the parent prefix while the first worker is in flight", concurrent.Read, ordered.Read)
	}
	if concurrent.IdealReuse >= ordered.IdealReuse || concurrent.Read != concurrent.IdealReuse || ordered.Read != ordered.IdealReuse {
		t.Fatalf("ideal follows causal order: concurrent %d/%d, ordered %d/%d (read/ideal)",
			concurrent.Read, concurrent.IdealReuse, ordered.Read, ordered.IdealReuse)
	}
	if again := replay(capture(1)); again.Read != concurrent.Read || again.IdealReuse != concurrent.IdealReuse {
		t.Fatalf("replay is not deterministic: %+v then %+v", concurrent, again)
	}
}

func TestRunRefusesZeroExchangeCaptures(t *testing.T) {
	zeroShape := func(route string) cellShape {
		s := defaultShape(route)
		s.steps = 0
		return s
	}
	oneShape := func(route string) cellShape {
		s := defaultShape(route)
		s.steps = 1
		return s
	}

	t.Run("summary only on both sides is refused", func(t *testing.T) {
		bd, cd := suite(t,
			map[string]cellShape{routeExplicit: zeroShape(routeExplicit), routeAutomatic: zeroShape(routeAutomatic)},
			map[string]cellShape{routeExplicit: zeroShape(routeExplicit), routeAutomatic: zeroShape(routeAutomatic)},
		)
		rep := mustRun(t, bd, cd, "")
		if rep.Passed || len(failuresMatching(rep, checkComparable)) == 0 {
			t.Fatalf("zero-exchange captures accepted: passed=%v failures=%v", rep.Passed, rep.Failures)
		}
	})

	t.Run("summary only on candidate is refused", func(t *testing.T) {
		bd, cd := suite(t,
			map[string]cellShape{routeExplicit: oneShape(routeExplicit), routeAutomatic: oneShape(routeAutomatic)},
			map[string]cellShape{routeExplicit: zeroShape(routeExplicit), routeAutomatic: oneShape(routeAutomatic)},
		)
		rep := mustRun(t, bd, cd, "")
		if rep.Passed || len(failuresMatching(rep, checkComparable)) == 0 {
			t.Fatalf("candidate zero-exchange capture accepted: passed=%v failures=%v", rep.Passed, rep.Failures)
		}
	})

	t.Run("summary only on base is refused", func(t *testing.T) {
		bd, cd := suite(t,
			map[string]cellShape{routeExplicit: zeroShape(routeExplicit), routeAutomatic: oneShape(routeAutomatic)},
			map[string]cellShape{routeExplicit: oneShape(routeExplicit), routeAutomatic: oneShape(routeAutomatic)},
		)
		rep := mustRun(t, bd, cd, "")
		if rep.Passed || len(failuresMatching(rep, checkComparable)) == 0 {
			t.Fatalf("base zero-exchange capture accepted: passed=%v failures=%v", rep.Passed, rep.Failures)
		}
	})

	t.Run("one valid exchange on both sides passes", func(t *testing.T) {
		bd, cd := suite(t,
			map[string]cellShape{routeExplicit: oneShape(routeExplicit), routeAutomatic: oneShape(routeAutomatic)},
			map[string]cellShape{routeExplicit: oneShape(routeExplicit), routeAutomatic: oneShape(routeAutomatic)},
		)
		rep := mustRun(t, bd, cd, "")
		if !rep.Passed {
			t.Fatalf("valid single-exchange captures rejected: %v", rep.Failures)
		}
	})
}
