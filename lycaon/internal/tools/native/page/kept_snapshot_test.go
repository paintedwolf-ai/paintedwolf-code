package page

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/go-rod/rod"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestASnapshotIsHandedOverWholeWithItsPage(t *testing.T) {
	pages := pagesession.NewRegistry(pagesession.Config{})
	held := &browser.HeldPage{Page: &rod.Page{}, Mount: &browser.CaptureFetch{}}
	t.Cleanup(func() {
		held.Page = nil
		pages.Close(context.Background())
	})
	entry, err := pages.Open(t.Context(), "session", held)
	testutil.FailErr(t, "open page", err)
	const address = "https://app.example.test/orders"
	out := &tools.ToolInvocationOut{}
	reply, err := snapshotHandlerWith(pages, nil, func(context.Context, *pagesession.Entry, browser.SnapshotOpts) (browser.CaptureResult, error) {
		return browser.CaptureResult{FinalURL: address, Snapshot: json.RawMessage(`{"role":"main","children":[{"role":"button","name":"Pay"}]}`)}, nil
	})(t.Context(), map[string]any{"id": entry.ID}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session"}, Effects: tools.InvocationEffects{Out: out},
	})
	testutil.FailErr(t, "take snapshot", err)
	if out.KeptResult == nil {
		t.Fatal("the snapshot was not handed over")
	}
	var shown, kept any
	testutil.FailErr(t, "decode reply", json.Unmarshal([]byte(reply), &shown))
	testutil.FailErr(t, "decode kept snapshot", json.Unmarshal([]byte(out.KeptResult.Text), &kept))
	if !reflect.DeepEqual(shown, kept) || !slices.Equal(out.KeptResult.Sources, []string{address}) {
		t.Fatalf("kept %+v from %v, reply %+v", kept, out.KeptResult.Sources, shown)
	}
}
