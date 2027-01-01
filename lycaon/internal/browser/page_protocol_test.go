package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"

	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelinearchive"
)

const (
	protocolSecret     = "pw-secret-protocol-marker-4417"
	protocolAttachment = "report.csv"
)

// pageProtocol answers the DevTools calls of one page, so a test decides which stage of a
// capture fails. It runs no page script: what the scripts do belongs to the browser tests.
type pageProtocol struct {
	events chan *cdp.Event
	png    []byte
	jpeg   []byte
	// driver answers a semantic driver method; ok:true when nil or when it returns nil.
	driver func(method, selector string) (any, error)
	// document names the document the page shows, when the test moves the page.
	document string
	// probe answers the measurement evaluation.
	probe func(selectors []string) (any, error)

	mu       sync.Mutex
	sessions int
	probes   int
	closed   bool
}

func (p *pageProtocol) Event() <-chan *cdp.Event { return p.events }

func (p *pageProtocol) emit(session string, event proto.Event) error {
	params, err := json.Marshal(event)
	if err != nil {
		return err
	}
	p.events <- &cdp.Event{SessionID: session, Method: event.ProtoEvent(), Params: params}
	return nil
}

func (p *pageProtocol) Call(ctx context.Context, session, method string, params any) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch method {
	case "Target.createBrowserContext":
		return []byte(`{"browserContextId":"context"}`), nil
	case "Target.createTarget":
		return []byte(`{"targetId":"page"}`), nil
	case "Target.attachToTarget":
		p.sessions++
		return json.Marshal(map[string]string{"sessionId": fmt.Sprintf("session-%d", p.sessions)})
	case "Target.getTargetInfo":
		return []byte(`{"targetInfo":{"targetId":"page","type":"page","url":"` + StaticOrigin + `"}}`), nil
	case "Page.getFrameTree":
		return json.Marshal(map[string]any{"frameTree": map[string]any{"frame": map[string]string{"id": "page", "loaderId": p.document}}})
	case "Target.closeTarget":
		p.closed = true
		return []byte(`{"success":true}`), nil
	case "Runtime.evaluate":
		return []byte(`{"result":{"type":"object","objectId":"window"}}`), nil
	case "Page.captureScreenshot":
		return json.Marshal(map[string]any{"data": p.png})
	case "Page.startScreencast":
		return []byte(`{}`), p.emit(session, &proto.PageScreencastFrame{
			Data:     p.jpeg,
			Metadata: &proto.PageScreencastFrameMetadata{Timestamp: proto.TimeSinceEpoch(nowWallMS() / 1000)},
		})
	case "Runtime.callFunctionOn":
		value, err := p.evaluate(params.(proto.RuntimeCallFunctionOn))
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"result": map[string]any{"type": "object", "objectId": "value", "value": value}})
	default:
		return []byte(`{}`), nil
	}
}

func (p *pageProtocol) evaluate(call proto.RuntimeCallFunctionOn) (any, error) {
	arg := func(i int, out any) error {
		raw, err := json.Marshal(call.Arguments[i].Value)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, out)
	}
	switch {
	case strings.Contains(call.FunctionDeclaration, "window.__lycaonDriver[method]"):
		var method string
		var opts struct{ Selector string }
		if err := errors.Join(arg(0, &method), arg(1, &opts)); err != nil {
			return nil, err
		}
		if p.driver != nil {
			if answer, err := p.driver(method, opts.Selector); err != nil || answer != nil {
				return answer, err
			}
		}
		return map[string]any{"ok": true}, nil
	case strings.Contains(call.FunctionDeclaration, "window.__lycaonDriver.reach("):
		p.probes++
		var selectors []string
		if err := arg(0, &selectors); err != nil {
			return nil, err
		}
		return p.probe(selectors)
	case strings.Contains(call.FunctionDeclaration, captureRegionsJS):
		return PageRegions{Complete: true, Width: 400, Height: 300}, nil
	default:
		return true, nil
	}
}

// protocolPool is a pool whose browser is the protocol. Use it inside a synctest bubble:
// the events a call emits are delivered before any host timer fires.
func protocolPool(t *testing.T, protocol *pageProtocol) *Pool {
	t.Helper()
	protocol.events = make(chan *cdp.Event, 16)
	var frame bytes.Buffer
	testutil.FailErr(t, "encode screencast frame", jpeg.Encode(&frame, solidFrame(40, 0), nil))
	protocol.jpeg = frame.Bytes()
	protocol.png = testSolidPNG(t, 400, 300, color.RGBA{R: 255, G: 255, B: 255, A: 255})

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		synctest.Wait()
		close(protocol.events)
	})
	b := rod.New().Context(ctx).NoDefaultDevice().Client(protocol)
	testutil.FailErr(t, "connect page protocol", b.Connect())
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Secret: protocolSecret, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
			Source: secretmatch.SourceRememberedMatch, NonDisclosable: true,
		}}
	})
	return &Pool{
		browser: b, disconnected: make(chan struct{}), downloads: t.TempDir(),
		projector: captureprojection.New(matcher, nil),
	}
}

func protocolProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testutil.FailErr(t, "write page", os.WriteFile(filepath.Join(dir, "index.html"), []byte("<p>page</p>"), 0o600))
	return dir
}

// attachingDrive answers the step on #ready with a title holding a secret, after the page
// saved an attachment, and refuses the step on #absent.
func attachingDrive(protocol *pageProtocol, pool *Pool) func(method, selector string) (any, error) {
	return func(method, selector string) (any, error) {
		switch {
		case method == "waitFor" && selector == "#ready":
			return map[string]any{"ok": true, "title": "ordinary " + protocolSecret}, errors.Join(
				os.WriteFile(filepath.Join(pool.downloads, "guid-1"), []byte("a,b\n"), 0o600),
				protocol.emit("", &proto.BrowserDownloadWillBegin{
					FrameID: "page", GUID: "guid-1", URL: StaticOrigin + protocolAttachment, SuggestedFilename: protocolAttachment,
				}),
				protocol.emit("", &proto.BrowserDownloadProgress{GUID: "guid-1", State: proto.BrowserDownloadProgressStateCompleted}),
			)
		case method == "waitFor":
			return map[string]any{"ok": false, "error": "no element matches " + selector}, nil
		}
		return nil, nil
	}
}

func assertScreenedLog(t *testing.T, log []json.RawMessage) {
	t.Helper()
	if len(log) != 1 || !strings.Contains(string(log[0]), "ordinary") || strings.Contains(string(log[0]), protocolSecret) {
		t.Fatalf("action log = %s, want the finished step without its secret", log)
	}
}

func assertAttachmentSaved(t *testing.T, pool *Pool, dir string, records []DownloadRecord) {
	t.Helper()
	if len(records) != 1 || records[0].State != DownloadCompleted || records[0].Path != filepath.Join(dir, protocolAttachment) {
		t.Fatalf("downloads = %+v, want the finished attachment", records)
	}
	data, err := os.ReadFile(records[0].Path)
	testutil.FailErr(t, "read attachment", err)
	staged, err := os.ReadDir(pool.downloads)
	testutil.FailErr(t, "read staging folder", err)
	if string(data) != "a,b\n" || len(staged) != 0 {
		t.Fatalf("attachment = %q with %d staged files left", data, len(staged))
	}
}

func TestFailedDriveReleasesThePreviewAndHandsOverItsAttachment(t *testing.T) {
	for _, mode := range []string{CaptureModeScreenshot, CaptureModeFilmstrip, CaptureModeTimeline} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				protocol := &pageProtocol{}
				pool := protocolPool(t, protocol)
				protocol.driver = attachingDrive(protocol, pool)
				saved := t.TempDir()
				var seen []string
				out, err := (&CapturePool{Pool: pool}).Capture(t.Context(), CaptureRequest{
					ProjectDir: protocolProject(t), Mode: mode, Width: 400, Height: 300, DownloadDir: saved,
					Actions: []CaptureAction{
						{Type: "wait_for", ActionLocator: ActionLocator{Selector: "#ready"}},
						{Type: "wait_for", ActionLocator: ActionLocator{Selector: "#absent"}},
					},
					Preview: &CapturePreview{
						Attach: func(*HeldPage) { seen = append(seen, "attach") },
						Driving: func(active bool) {
							seen = append(seen, map[bool]string{true: "driving", false: "idle"}[active])
						},
						Action: func(act CaptureAction, _ json.RawMessage) { seen = append(seen, act.Selector) },
						Detach: func() { seen = append(seen, "detach") },
					},
				})
				var reject *browserengine.RejectError
				if !errors.As(err, &reject) || reject.Code != policycode.CaptureActionFailed || reject.Data["index"] != 1 {
					t.Fatalf("err = %v, want the second step's rejection", err)
				}
				if want := []string{"attach", "driving", "#ready", "idle", "detach"}; !slices.Equal(seen, want) {
					t.Fatalf("preview saw %v, want %v", seen, want)
				}
				assertAttachmentSaved(t, pool, saved, out.Downloads)
				if !protocol.closed {
					t.Fatal("the failed capture left its page open")
				}
				if mode != CaptureModeTimeline {
					return
				}
				assertScreenedLog(t, out.ActionLog)
				if out.Mime != timelinearchive.Mime || len(out.Bytes) == 0 || out.Timeline == nil ||
					len(out.Timeline.Actions) != 2 || !out.Timeline.Actions[0].OK || out.Timeline.Actions[1].OK {
					t.Fatalf("the recording up to the failure is missing: mime=%q bytes=%d timeline=%+v", out.Mime, len(out.Bytes), out.Timeline)
				}
			})
		})
	}
}

func TestSnapshotFailureKeepsWhatTheFinishedDriveProduced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		protocol := &pageProtocol{}
		pool := protocolPool(t, protocol)
		drive := attachingDrive(protocol, pool)
		gone := errors.New("renderer is gone")
		protocol.driver = func(method, selector string) (any, error) {
			if method == "snapshot" {
				return nil, gone
			}
			return drive(method, selector)
		}
		saved := t.TempDir()
		out, err := (&CapturePool{Pool: pool}).Capture(t.Context(), CaptureRequest{
			ProjectDir: protocolProject(t), Width: 400, Height: 300, DownloadDir: saved,
			Actions: []CaptureAction{{Type: "wait_for", ActionLocator: ActionLocator{Selector: "#ready"}}},
		})
		if !errors.Is(err, gone) {
			t.Fatalf("err = %v, want the snapshot failure", err)
		}
		rej := &browserengine.RejectError{}
		if !errors.As(err, &rej) || rej.Data["completed_action_count"] != 1 {
			t.Fatalf("err = %v, want it to name the step already carried out", err)
		}
		assertScreenedLog(t, out.ActionLog)
		assertAttachmentSaved(t, pool, saved, out.Downloads)
	})
}

func TestCaptureWithoutScreeningReturnsNoPageContent(t *testing.T) {
	for _, mode := range []string{CaptureModeScreenshot, CaptureModeFilmstrip, CaptureModeTimeline} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				protocol := &pageProtocol{driver: func(string, string) (any, error) {
					return map[string]any{"ok": true, "title": protocolSecret}, nil
				}}
				pool := protocolPool(t, protocol)
				pool.SetCaptureProjector(nil)
				out, err := (&CapturePool{Pool: pool}).Capture(t.Context(), CaptureRequest{
					ProjectDir: protocolProject(t), Mode: mode, Width: 400, Height: 300,
					Actions: []CaptureAction{{Type: "wait", Wait: "idle"}},
				})
				if !errors.Is(err, captureprojection.ErrUnavailable) {
					t.Fatalf("err = %v, want ErrUnavailable", err)
				}
				raw, err := json.Marshal(out)
				testutil.FailErr(t, "encode result", err)
				if len(out.Bytes) != 0 || len(out.ActionLog) != 0 || out.Timeline != nil || bytes.Contains(raw, []byte(protocolSecret)) {
					t.Fatalf("unscreened content was returned: %d bytes, %s", len(out.Bytes), raw)
				}
			})
		})
	}
}

func TestMeasurementTakesGeometryAndReachFromOneEvaluation(t *testing.T) {
	node := func(left float64) map[string]any {
		return map[string]any{
			"count": 1, "rendered": true, "styles": map[string]string{"display": "block"},
			"rect": map[string]float64{"x": left, "width": 10, "height": 10, "left": left, "right": left + 10, "bottom": 10},
		}
	}
	reach := func(selector, state string) map[string]any {
		return map[string]any{"selector": selector, "reach": map[string]any{"state": state}}
	}
	lost := errors.New("semantic driver reach unavailable")
	for _, tc := range []struct {
		name  string
		reach []any
		err   error
		ok    bool
	}{
		{name: "matching reply", reach: []any{reach("#a", ReachReceives), reach("#b", ReachClipped)}, ok: true},
		{name: "reach for other elements", reach: []any{reach("#b", ReachClipped), reach("#a", ReachReceives)}},
		{name: "no reach", reach: []any{}},
		{name: "driver lost", err: lost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				protocol := &pageProtocol{probe: func(selectors []string) (any, error) {
					if !slices.Equal(selectors, []string{"#a", "#b"}) {
						return nil, errors.New("probed other selectors")
					}
					return map[string]any{"nodes": []any{node(0), node(30)}, "reach": tc.reach}, tc.err
				}}
				pool := protocolPool(t, protocol)
				held, err := OpenHeld(t.Context(), pool, OpenOpts{ProjectDir: protocolProject(t), Width: 400, Height: 300})
				testutil.FailErr(t, "open held page", err)
				defer func() { _ = held.Close(t.Context()) }()
				got, err := MeasureHeld(t.Context(), held, "page_1", MeasureRequest{Selectors: []string{"#a", " #b ", "#a"}})
				if protocol.probes != 1 {
					t.Fatalf("measurement evaluated the page %d times, want once", protocol.probes)
				}
				if !tc.ok {
					if err == nil || len(got.Elements) != 0 || (tc.err != nil && !errors.Is(err, tc.err)) {
						t.Fatalf("measurement = %+v, err = %v, want a refusal without geometry", got.Elements, err)
					}
					return
				}
				testutil.FailErr(t, "measure", err)
				if got.PageID != "page_1" || len(got.Elements) != 2 ||
					got.Elements[0].Rect.Left != 0 || got.Elements[0].Reach.State != ReachReceives ||
					got.Elements[1].Rect.Left != 30 || got.Elements[1].Reach.State != ReachClipped {
					t.Fatalf("measurement = %+v", got)
				}
			})
		})
	}
}
