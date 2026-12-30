package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelinearchive"
)

// solidFrame is a 160×90 frame filled with one gray level, with the given top rows painted white.
func solidFrame(level uint8, whiteRows int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 160, 90))
	for y := range 90 {
		for x := range 160 {
			c := color.RGBA{R: level, G: level, B: level, A: 255}
			if y < whiteRows {
				c = color.RGBA{R: 255, G: 255, B: 255, A: 255}
			}
			img.Set(x, y, c)
		}
	}
	return img
}

func framesFrom(t *testing.T, specs []struct {
	at    float64
	white int
}) []screenedFrame {
	t.Helper()
	out := make([]screenedFrame, 0, len(specs))
	var prev *luma
	for _, s := range specs {
		img := solidFrame(40, s.white)
		grid := lumaGrid(img)
		f := screenedFrame{atMS: s.at, image: img}
		if prev != nil {
			f.changed = grid.changedFraction(prev)
		}
		prev = grid
		out = append(out, f)
	}
	return out
}

func TestChangedFractionMeasuresTheShareOfTheViewportThatRepainted(t *testing.T) {
	a, b := lumaGrid(solidFrame(40, 0)), lumaGrid(solidFrame(40, 45))
	if got := b.changedFraction(a); math.Abs(got-0.5) > 0.02 {
		t.Fatalf("half the frame repainted, fraction = %v", got)
	}
	if got := a.changedFraction(a); got != 0 {
		t.Fatalf("identical frames changed %v", got)
	}
}

func TestSummaryDerivesStabilityShiftsTasksRequestsAndWatchedJumps(t *testing.T) {
	frames := framesFrom(t, []struct {
		at    float64
		white int
	}{{0, 0}, {120, 0}, {420, 30}, {460, 60}, {900, 60}, {1400, 60}})
	m := timelinearchive.Manifest{
		DurationMS: 1500,
		Actions:    []timelinearchive.Action{{Index: 0, Type: "click", Label: "click #go", StartMS: 50, EndMS: 150, OK: true}},
		Events: []timelinearchive.Event{
			{AtMS: 110, Kind: "layout_shift", Detail: map[string]any{"value": 0.3, "had_recent_input": true}},
			{AtMS: 430, Kind: "layout_shift", Detail: map[string]any{"value": 0.12, "sources": []any{"banner"}}},
			{AtMS: 470, Kind: "layout_shift", Detail: map[string]any{"value": 0.05}},
			{AtMS: 200, Kind: "long_task", Detail: map[string]any{"duration_ms": 80.0}},
			{AtMS: 300, Kind: "request", Detail: map[string]any{"status": 200.0}},
			{AtMS: 310, Kind: "request", Detail: map[string]any{"status": 500.0}},
			{AtMS: 320, Kind: "request", Detail: map[string]any{"failure": "net::ERR_FAILED"}},
			{AtMS: 330, Kind: "error", Detail: map[string]any{"message": "boom"}},
		},
		Watch: []timelinearchive.WatchTrack{{Selector: "#content", Samples: []timelinearchive.WatchSample{
			{AtMS: 0, Present: true, Box: &timelinearchive.Box{X: 0, Y: 100, Width: 800, Height: 50}},
			{AtMS: 430, Present: true, Box: &timelinearchive.Box{X: 0, Y: 220, Width: 800, Height: 50}},
			{AtMS: 431, Present: true, Box: &timelinearchive.Box{X: 0, Y: 220.4, Width: 800, Height: 50}},
		}}},
	}
	s := summarize(m, frames)
	if s.VisuallyStableAtMS != 460 || s.StillChangingAtEnd || len(s.VisualChanges) != 2 {
		t.Fatalf("stability = %v still=%v changes=%+v", s.VisuallyStableAtMS, s.StillChangingAtEnd, s.VisualChanges)
	}
	if s.LayoutShift.Count != 2 || s.LayoutShift.Total != 0.17 || s.LayoutShift.Worst.AtMS != 430 || len(s.LayoutShift.Worst.Sources) != 1 {
		t.Fatalf("layout shift = %+v (input-driven shifts are totalled apart)", s.LayoutShift)
	}
	if s.LayoutShift.AfterInput != (timelinearchive.ShiftTotal{Total: 0.3, Count: 1}) {
		t.Fatalf("input-driven shifts = %+v", s.LayoutShift.AfterInput)
	}
	if s.LongTasks != (timelinearchive.LongTasks{Count: 1, TotalMS: 80, MaxMS: 80}) {
		t.Fatalf("long tasks = %+v", s.LongTasks)
	}
	if s.Requests != 3 || s.FailedRequests != 2 || s.Errors != 1 {
		t.Fatalf("requests=%d failed=%d errors=%d", s.Requests, s.FailedRequests, s.Errors)
	}
	w := s.Watch[0]
	if len(w.Jumps) != 1 || w.Jumps[0].DY != 120 || w.MaxDisplacementPX != 120.4 || w.SettledMS != 430 || !w.Present {
		t.Fatalf("watch = %+v", w)
	}
}

func TestSheetShowsStartEndActionsAndChangesWithinItsCellCount(t *testing.T) {
	specs := make([]struct {
		at    float64
		white int
	}, 40)
	for i := range specs {
		specs[i].at = float64(i * 50)
		// The page repaints every frame, then holds still for the last ten.
		specs[i].white = (min(i, 29) % 7) * 10
	}
	frames := framesFrom(t, specs)
	m := timelinearchive.Manifest{DurationMS: 2000, Actions: []timelinearchive.Action{{Label: "click #a", EndMS: 300}, {Label: "type hello", EndMS: 800}}}
	s := summarize(m, frames)
	if len(s.Sheet) != sheetCells {
		t.Fatalf("sheet has %d cells, want %d", len(s.Sheet), sheetCells)
	}
	whys := map[string]bool{}
	for i, c := range s.Sheet {
		whys[c.Why] = true
		if i > 0 && c.Frame <= s.Sheet[i-1].Frame {
			t.Fatalf("sheet is not in frame order: %+v", s.Sheet)
		}
	}
	for _, want := range []string{"start", "end", "after click #a", "after type hello", "last change"} {
		if !whys[want] {
			t.Fatalf("sheet lacks %q: %+v", want, s.Sheet)
		}
	}
}

func TestFramesInWindowStartsFromThePaintOnScreenWhenRecordingBegan(t *testing.T) {
	frames := []recordedFrame{{wallMS: 90}, {wallMS: 95}, {wallMS: 120}, {wallMS: 300}, {wallMS: 900}}
	got := framesInWindow(frames, 100, 500)
	if len(got) != 3 || got[0].wallMS != 95 || got[2].wallMS != 300 {
		t.Fatalf("window = %+v", got)
	}
	thin := thinFrames(make([]recordedFrame, 1000), 300)
	if len(thin) != 300 {
		t.Fatalf("thinned to %d", len(thin))
	}
}

func TestBracketingMaskCoversTextOnEitherSideOfAFrame(t *testing.T) {
	const secret = "bracketing-mask-secret"
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Secret: secret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
			Source: secretmatch.SourceRememberedMatch, NonDisclosable: true,
		}}
	})
	projector := captureprojection.New(matcher, nil)

	rects := []captureprojection.Rect{
		{X: 10, Y: 10, Width: 20, Height: 20},
		{X: 50, Y: 10, Width: 20, Height: 20},
		{X: 90, Y: 10, Width: 20, Height: 20},
	}
	samples := []regionSample{{wallMS: 100}, {wallMS: 200}, {wallMS: 300}}
	masks := make([]captureprojection.RasterMask, len(rects))
	for i, r := range rects {
		spans := make([]captureprojection.TextSpan, len(secret))
		for pos := range len(secret) {
			spans[pos] = captureprojection.TextSpan{Start: pos, End: pos + 1, Rects: []captureprojection.Rect{r}}
		}
		mask, err := projector.ScreenRegions(
			t.Context(),
			captureprojection.Scope{},
			120,
			40,
			[]captureprojection.Region{{
				Text:  secret,
				Spans: spans,
			}},
			true,
		)
		testutil.FailErr(t, "screen sample region", err)
		if mask.Empty() {
			t.Fatalf("sample %d produced an empty mask", i)
		}
		masks[i] = mask
	}

	if _, ok := bracketingMask(nil, nil, 150); ok {
		t.Fatal("a frame with no screening samples was allowed")
	}

	base := image.NewRGBA(image.Rect(0, 0, 120, 40))
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	for y := range 40 {
		for x := range 120 {
			base.SetRGBA(x, y, white)
		}
	}
	var rawPNG bytes.Buffer
	testutil.FailErr(t, "encode white frame", png.Encode(&rawPNG, base))

	points := [3]image.Point{{X: 20, Y: 20}, {X: 60, Y: 20}, {X: 100, Y: 20}}
	untouched := image.Point{X: 5, Y: 5}
	maskedColor := color.RGBA{R: 20, G: 24, B: 31, A: 255}
	cases := []struct {
		at     float64
		masked [3]bool
	}{
		{at: 50, masked: [3]bool{true, false, false}},
		{at: 150, masked: [3]bool{true, true, false}},
		{at: 250, masked: [3]bool{false, true, true}},
		{at: 350, masked: [3]bool{false, false, true}},
	}
	for _, tc := range cases {
		mask, ok := bracketingMask(samples, masks, tc.at)
		if !ok {
			t.Fatalf("frame at %v had no mask", tc.at)
		}
		out, err := mask.Apply("image/png", rawPNG.Bytes())
		testutil.FailErr(t, "apply bracketing mask", err)
		img, err := png.Decode(bytes.NewReader(out))
		testutil.FailErr(t, "decode masked frame", err)
		if got := color.RGBAModel.Convert(img.At(untouched.X, untouched.Y)).(color.RGBA); got != white {
			t.Fatalf("at %v: untouched pixel %v = %+v, want %+v", tc.at, untouched, got, white)
		}
		for i, pt := range points {
			got := color.RGBAModel.Convert(img.At(pt.X, pt.Y)).(color.RGBA)
			want := white
			if tc.masked[i] {
				want = maskedColor
			}
			if got != want {
				t.Fatalf("at %v: sample %d pixel %v = %+v, want %+v", tc.at, i, pt, got, want)
			}
		}
	}
}

func TestRecordFailureReturnsCompletedActionsAndContextError(t *testing.T) {
	const countingPage = `<!doctype html>
<button id="count" onclick="window.__clicks = (window.__clicks || 0) + 1; this.textContent = 'Clicks: ' + window.__clicks;">Clicks: 0</button>`

	readClicks := func(t *testing.T, held *HeldPage) int {
		t.Helper()
		res, err := held.Page.Context(t.Context()).Eval(`() => window.__clicks || 0`)
		testutil.FailErr(t, "read click count", err)
		return res.Value.Int()
	}

	t.Run("screening failure returns completed actions without leaking raw results", func(t *testing.T) {
		held := openHeldHTML(t, countingPage)
		held.Projector = nil
		zero := 0
		rec, err := held.Record(
			t.Context(),
			[]CaptureAction{{Type: "click", ActionLocator: ActionLocator{Selector: "#count"}}},
			RecordOpts{TailMS: &zero},
			nil,
		)
		if !errors.Is(err, captureprojection.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if len(rec.Actions) != 1 || !rec.Actions[0].OK {
			t.Fatalf("completed actions lost on screening failure: %+v", rec.Actions)
		}
		if len(rec.Results) != 0 {
			t.Fatalf("unscreened results must not be returned when screening fails: %+v", rec.Results)
		}
		if got := readClicks(t, held); got != 1 {
			t.Fatalf("page clicks = %d, want 1", got)
		}
	})

	t.Run("context canceled after last action returns context error and action report", func(t *testing.T) {
		held := openHeldHTML(t, countingPage)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tail := 500
		rec, err := held.Record(
			ctx,
			[]CaptureAction{{Type: "click", ActionLocator: ActionLocator{Selector: "#count"}}},
			RecordOpts{TailMS: &tail},
			func(CaptureAction, json.RawMessage) { cancel() },
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(rec.Actions) != 1 || !rec.Actions[0].OK || len(rec.Results) != 1 {
			t.Fatalf("completed action report lost on cancellation: actions=%+v results=%d", rec.Actions, len(rec.Results))
		}
		if got := readClicks(t, held); got != 1 {
			t.Fatalf("page clicks = %d, want 1", got)
		}
	})
}

func TestTimelineManifestScreensEventTextAndPreservesActionLabels(t *testing.T) {
	const secret = "timeline-managed-value"
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Secret: secret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
			Source: secretmatch.SourceRememberedMatch, NonDisclosable: true,
		}}
	})
	const label = "<next> & finish"
	manifest := timelinearchive.Manifest{
		Actions: []timelinearchive.Action{{Label: label, OK: true}},
		Events:  []timelinearchive.Event{{Kind: "console", AtMS: 25, Detail: map[string]any{"text": "result: " + secret}}},
	}
	got, err := screenManifest(t.Context(), &HeldPage{Projector: captureprojection.New(matcher, nil)}, manifest)
	testutil.FailErr(t, "screen timeline manifest", err)
	if len(got.Actions) != 1 || got.Actions[0] != manifest.Actions[0] || len(got.Events) != 1 {
		t.Fatalf("screened timeline lost an action or event: %+v", got)
	}
	event := got.Events[0]
	text, ok := event.Detail["text"].(string)
	if event.Kind != "console" || event.AtMS != 25 || !ok || !strings.HasPrefix(text, "result: ") || strings.Contains(text, secret) {
		t.Fatalf("screened event = %+v", event)
	}
}

func TestTimelineSummaryCountsFailedRequestsThroughTimelineEvents(t *testing.T) {
	in := timelineInput{
		startWallMS: 1000,
		network: []NetworkRecord{
			{Method: "GET", URL: "https://example.test/ok", Status: 399, wallMS: 1010},
			{Method: "GET", URL: "https://example.test/client", Status: 400, wallMS: 1020},
			{Method: "GET", URL: "https://example.test/server", Status: 500, wallMS: 1030},
			{Method: "GET", URL: "https://example.test/conn", Failure: "net::ERR_CONNECTION_REFUSED", wallMS: 1040},
			{Method: "GET", URL: "https://example.test/both", Status: 500, Failure: "net::ERR_FAILED", wallMS: 1050},
		},
	}
	manifest := timelinearchive.Manifest{
		DurationMS: 100,
		Events:     timelineEvents(in),
	}
	got := summarize(manifest, []screenedFrame{{atMS: 0}})
	if got.Requests != 5 {
		t.Fatalf("Requests = %d, want 5", got.Requests)
	}
	if got.FailedRequests != 4 {
		t.Fatalf("FailedRequests = %d, want 4 (399 ok; 400, 500, connection failure, and combined counted once each)", got.FailedRequests)
	}
}
