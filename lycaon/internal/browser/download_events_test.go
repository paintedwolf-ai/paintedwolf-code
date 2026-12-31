package browser

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"

	"github.com/lycaon/lycaon/internal/testutil"
)

type downloadProtocol chan *cdp.Event

func (p downloadProtocol) Event() <-chan *cdp.Event { return p }

func (p downloadProtocol) Call(_ context.Context, _, method string, _ any) ([]byte, error) {
	if method == "Target.attachToTarget" {
		return []byte(`{"sessionId":"page-session"}`), nil
	}
	return []byte(`{}`), nil
}

func (p downloadProtocol) emit(t *testing.T, session string, event proto.Event) {
	t.Helper()
	params, err := json.Marshal(event)
	testutil.FailErr(t, "marshal event", err)
	p <- &cdp.Event{SessionID: session, Method: event.ProtoEvent(), Params: params}
}

func TestDownloadsFollowTheInitiatingFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		protocol := make(downloadProtocol)
		defer close(protocol)
		client := rod.New().Context(t.Context()).NoDefaultDevice().Client(protocol)
		testutil.FailErr(t, "connect", client.Connect())
		page, err := client.PageFromTarget("page")
		testutil.FailErr(t, "attach", err)
		staging, dir := t.TempDir(), t.TempDir()
		d := watchDownloads(t.Context(), page, staging, "", dir, admitAny)

		begin := func(frame proto.PageFrameID, guid string) {
			protocol.emit(t, "", proto.BrowserDownloadWillBegin{FrameID: frame, GUID: guid, SuggestedFilename: guid})
		}
		protocol.emit(t, "other", proto.PageFrameAttached{FrameID: "foreign", ParentFrameID: "another-page"})
		begin("foreign", "ignored")
		protocol.emit(t, "page-session", proto.PageFrameAttached{FrameID: "child", ParentFrameID: "page"})
		protocol.emit(t, "page-session", proto.PageFrameDetached{FrameID: "child", Reason: proto.PageFrameDetachedReasonSwap})
		protocol.emit(t, "child-session", proto.PageFrameAttached{FrameID: "inner", ParentFrameID: "child"})
		begin("inner", "accepted")
		protocol.emit(t, "page-session", proto.PageFrameDetached{FrameID: "child", Reason: proto.PageFrameDetachedReasonRemove})
		begin("inner", "late")
		stage(t, staging, "accepted", []byte("nested"))
		protocol.emit(t, "", proto.BrowserDownloadProgress{GUID: "accepted", State: proto.BrowserDownloadProgressStateCompleted})
		begin("page", "top")
		protocol.emit(t, "", proto.BrowserDownloadProgress{GUID: "top", State: proto.BrowserDownloadProgressStateCanceled})
		synctest.Wait()

		got := finishDownloads(d, t.Context(), t.Context())
		path := filepath.Join(dir, "accepted")
		if len(got) != 2 || got[0].State != DownloadCompleted || got[0].Path != path || got[1].State != DownloadCanceled {
			t.Fatalf("downloads = %+v", got)
		}
		data, err := os.ReadFile(path)
		testutil.FailErr(t, "read nested download", err)
		if string(data) != "nested" {
			t.Fatalf("saved %q", data)
		}
	})
}
