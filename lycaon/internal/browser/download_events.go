package browser

import (
	"context"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// downloadSettle bounds the wait for an attachment that a step may have started,
// and downloadFinish bounds the wait for started attachments to finish.
var (
	downloadSettle = 750 * time.Millisecond
	downloadFinish = 15 * time.Second
)

// setDownloadBehavior makes a page context's downloads explicit. Without a destination
// the user chose, every download is denied; with one, the browser saves into staging.
func setDownloadBehavior(ctx context.Context, b *rod.Browser, id proto.BrowserBrowserContextID, dir string) error {
	req := proto.BrowserSetDownloadBehavior{
		Behavior:         proto.BrowserSetDownloadBehaviorBehaviorDeny,
		BrowserContextID: id,
		EventsEnabled:    true,
	}
	if dir != "" {
		req.Behavior = proto.BrowserSetDownloadBehaviorBehaviorAllowAndName
		req.DownloadPath = dir
	}
	return req.Call(b.Context(ctx))
}

type downloadEntry struct {
	record DownloadRecord
	guid   string
	done   bool
}

// pageDownloads observes the attachments started by one page's frames. The browser
// saves into staging, inside its own write roots; the host publishes completed files
// into dir, the destination the user chose.
type pageDownloads struct {
	staging  string
	holdRoot string
	dir      string
	admit    AdmitDownloads
	mu       sync.Mutex
	entries  []*downloadEntry
	changed  chan struct{}
}

// watchDownloads listens for the page's lifetime, or until ctx ends.
//
//nolint:contextcheck // Download events follow the page lifetime, bounded by the request.
func watchDownloads(ctx context.Context, page *rod.Page, staging, holdRoot, dir string, admit AdmitDownloads) *pageDownloads {
	d := &pageDownloads{staging: staging, holdRoot: holdRoot, dir: dir, admit: admit, changed: make(chan struct{}, 1)}
	listenCtx, cancel := context.WithCancel(page.GetContext())
	context.AfterFunc(ctx, cancel)
	b := page.Browser().Context(listenCtx)
	go d.listen(page.FrameID, b.Event())
	return d
}

// Browser download events span every page. Consume them in the same stream as
// frame events so a download between attachment and removal keeps its owner.
func (d *pageDownloads) listen(root proto.PageFrameID, events <-chan *rod.Message) {
	parents := downloadFrames{root: ""}
	for msg := range events {
		var attach proto.PageFrameAttached
		var detach proto.PageFrameDetached
		var start proto.BrowserDownloadWillBegin
		var progress proto.BrowserDownloadProgress
		switch {
		case msg.Load(&attach):
			if _, owned := parents[attach.ParentFrameID]; owned {
				parents[attach.FrameID] = attach.ParentFrameID
			}
		case msg.Load(&detach):
			// A process swap keeps the frame in this page.
			if detach.Reason == proto.PageFrameDetachedReasonRemove {
				parents.remove(detach.FrameID)
			}
		case msg.Load(&start):
			if _, owned := parents[start.FrameID]; owned {
				d.begin(&start)
			}
		case msg.Load(&progress):
			d.progress(&progress)
		}
	}
}

type downloadFrames map[proto.PageFrameID]proto.PageFrameID

func (parents downloadFrames) remove(id proto.PageFrameID) {
	if _, owned := parents[id]; !owned {
		return
	}
	delete(parents, id)
	for frame, parent := range parents {
		if parent == id {
			parents.remove(frame)
		}
	}
}

func (d *pageDownloads) notify() {
	select {
	case d.changed <- struct{}{}:
	default:
	}
}

func (d *pageDownloads) begin(e *proto.BrowserDownloadWillBegin) {
	d.mu.Lock()
	state := DownloadPending
	if d.dir == "" {
		state = DownloadDenied
	}
	d.entries = append(d.entries, &downloadEntry{guid: e.GUID, done: d.dir == "", record: DownloadRecord{
		URL: e.URL, SuggestedFilename: e.SuggestedFilename, State: state,
	}})
	d.mu.Unlock()
	d.notify()
}

func (d *pageDownloads) progress(e *proto.BrowserDownloadProgress) {
	d.mu.Lock()
	for _, entry := range d.entries {
		if entry.guid != e.GUID || entry.done {
			continue
		}
		switch e.State {
		case proto.BrowserDownloadProgressStateCompleted:
			entry.done = true
			entry.record.State = DownloadCompleted
		case proto.BrowserDownloadProgressStateCanceled:
			entry.done = true
			entry.record.State = DownloadCanceled
		case proto.BrowserDownloadProgressStateInProgress:
		}
	}
	d.mu.Unlock()
	d.notify()
}

func (d *pageDownloads) settled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, entry := range d.entries {
		if !entry.done {
			return false
		}
	}
	return true
}

// wait gives attachments the drive started a short time to complete.
func (d *pageDownloads) wait(ctx context.Context) {
	settle := time.NewTimer(downloadSettle)
	defer settle.Stop()
	finish := time.NewTimer(downloadFinish)
	defer finish.Stop()
	quiet := false
	for !quiet || !d.settled() {
		select {
		case <-ctx.Done():
			return
		case <-finish.C:
			return
		case <-settle.C:
			quiet = true
		case <-d.changed:
		}
	}
}
