package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// Download outcomes reported for a page attachment.
const (
	DownloadCompleted = "completed"
	DownloadDenied    = "denied"
	DownloadCanceled  = "canceled"
	DownloadPending   = "incomplete"
)

// downloadSettle bounds the wait for an attachment that a step may have started,
// and downloadFinish bounds the wait for started attachments to finish.
var (
	downloadSettle = 750 * time.Millisecond
	downloadFinish = 15 * time.Second
)

// DownloadRecord describes one attachment the page asked the browser to save.
// A file exists only when State is completed, at Path inside the chosen destination.
type DownloadRecord struct {
	URL               string `json:"url,omitempty"`
	SuggestedFilename string `json:"suggested_filename,omitempty"`
	State             string `json:"state"`
	Path              string `json:"path,omitempty"`
	Bytes             int64  `json:"bytes,omitempty"`
	SHA256            string `json:"sha256,omitempty"`
}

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
	staging string
	dir     string
	record  func(path string)
	frame   proto.PageFrameID
	mu      sync.Mutex
	entries []*downloadEntry
	changed chan struct{}
	once    sync.Once
	result  []DownloadRecord
}

// watchDownloads listens for the page's lifetime, or until ctx ends.
//
//nolint:contextcheck // Download events follow the page lifetime, bounded by the request.
func watchDownloads(ctx context.Context, page *rod.Page, staging, dir string, record func(path string)) *pageDownloads {
	d := &pageDownloads{staging: staging, dir: dir, record: record, frame: proto.PageFrameID(page.TargetID), changed: make(chan struct{}, 1)}
	listenCtx, cancel := context.WithCancel(page.GetContext())
	context.AfterFunc(ctx, cancel)
	b := page.Browser().Context(listenCtx)
	wait := b.EachEvent(func(e *proto.BrowserDownloadWillBegin) {
		d.begin(e)
	}, func(e *proto.BrowserDownloadProgress) {
		d.progress(e)
	})
	go wait()
	return d
}

func (d *pageDownloads) notify() {
	select {
	case d.changed <- struct{}{}:
	default:
	}
}

func (d *pageDownloads) begin(e *proto.BrowserDownloadWillBegin) {
	if e.FrameID != d.frame {
		return
	}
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

// finish waits briefly for attachments the drive started, publishes each completed
// file under its sanitized suggested name inside the destination, and removes its staged files.
func (d *pageDownloads) finish(ctx context.Context) []DownloadRecord {
	if d == nil {
		return nil
	}
	d.once.Do(func() { d.result = d.collect(ctx) })
	return d.result
}

func (d *pageDownloads) collect(ctx context.Context) []DownloadRecord {
	settle := time.NewTimer(downloadSettle)
	defer settle.Stop()
	finish := time.NewTimer(downloadFinish)
	defer finish.Stop()
	quiet := false
wait:
	for !quiet || !d.settled() {
		select {
		case <-ctx.Done():
			break wait
		case <-finish.C:
			break wait
		case <-settle.C:
			quiet = true
		case <-d.changed:
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]DownloadRecord, 0, len(d.entries))
	for _, entry := range d.entries {
		record := entry.record
		if d.dir != "" && record.State == DownloadCompleted {
			if err := publishDownload(d.dir, filepath.Join(d.staging, entry.guid), d.record, &record); err != nil {
				record.State = DownloadCanceled
				record.Path = ""
			}
		}
		out = append(out, record)
	}
	if d.staging != "" {
		for _, entry := range d.entries {
			_ = os.Remove(filepath.Join(d.staging, entry.guid))
		}
	}
	return out
}

// publishDownload copies the staged file to a free name in dir. recordPath, when set,
// sees each candidate path before it is created so a rewind can remove the file.
func publishDownload(dir, staged string, recordPath func(string), record *DownloadRecord) error {
	src, err := os.Open(staged)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	name := safeDownloadName(record.SuggestedFilename)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 0; i < 100; i++ {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		target := filepath.Join(dir, candidate)
		if recordPath != nil {
			recordPath(target)
		}
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return err
		}
		result, err := fseffect.Replace(fseffect.ReplaceRequest{
			Location:     fseffect.Location{Root: dir, Rel: candidate},
			Source:       src,
			Mode:         0o644,
			BeforeCommit: refuseExisting,
		})
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		record.Path, record.Bytes, record.SHA256 = target, result.Bytes, result.SHA256
		return nil
	}
	return os.ErrExist
}

// refuseExisting keeps a chosen folder's files: a taken name moves to the next candidate.
func refuseExisting(target fseffect.Target, _ fseffect.Result) error {
	_, err := target.Lstat()
	if err == nil {
		return os.ErrExist
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func safeDownloadName(name string) string {
	name = filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		name = "download"
	} else if strings.HasPrefix(name, ".") {
		name = "download" + name
	}
	if len(name) > 200 {
		name = name[len(name)-200:]
	}
	return name
}
