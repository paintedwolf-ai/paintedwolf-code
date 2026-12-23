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
	"github.com/lycaon/lycaon/internal/sourceblob"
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
	// Refusal is why the caller did not admit a denied attachment.
	Refusal error `json:"-"`
}

// DownloadCandidate is one completed attachment at the path it is about to take.
type DownloadCandidate struct {
	Path   string
	Bytes  int64
	SHA256 string
	// Content is empty when the attachment is larger than a review shows.
	Content []byte
}

// AdmitDownload decides whether an attachment may appear at its final path.
type AdmitDownload func(ctx context.Context, file DownloadCandidate) error

// errDownloadRefused marks the caller's own decision, as opposed to a failed copy.
type errDownloadRefused struct{ cause error }

func (e errDownloadRefused) Error() string { return e.cause.Error() }
func (e errDownloadRefused) Unwrap() error { return e.cause }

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
	admit   AdmitDownload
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
func watchDownloads(ctx context.Context, page *rod.Page, staging, dir string, admit AdmitDownload) *pageDownloads {
	d := &pageDownloads{staging: staging, dir: dir, admit: admit, frame: proto.PageFrameID(page.TargetID), changed: make(chan struct{}, 1)}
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

// finish waits within the drive for attachments it started, then within the call
// publishes each completed file under its sanitized suggested name inside the
// destination, and removes its staged files.
func (d *pageDownloads) finish(drive, call context.Context) []DownloadRecord {
	if d == nil {
		return nil
	}
	d.once.Do(func() {
		d.wait(drive)
		d.result = d.publish(call)
	})
	return d.result
}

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

func (d *pageDownloads) publish(ctx context.Context) []DownloadRecord {
	// A review may wait for a person, so page events keep flowing meanwhile.
	d.mu.Lock()
	entries := make([]downloadEntry, 0, len(d.entries))
	for _, entry := range d.entries {
		entries = append(entries, *entry)
	}
	d.mu.Unlock()
	out := make([]DownloadRecord, 0, len(entries))
	for _, entry := range entries {
		record := entry.record
		staged := filepath.Join(d.staging, entry.guid)
		if d.dir != "" && record.State == DownloadCompleted {
			if err := publishDownload(ctx, d.dir, staged, d.admit, &record); err != nil {
				record.State = DownloadCanceled
				var refused errDownloadRefused
				if errors.As(err, &refused) {
					record.State, record.Refusal = DownloadDenied, refused.cause
				}
			}
		}
		if d.staging != "" {
			_ = os.Remove(staged)
		}
		out = append(out, record)
	}
	return out
}

// publishDownload copies the staged file to a free name in dir. admit reviews the
// copied bytes at each free path before the file appears there.
func publishDownload(ctx context.Context, dir, staged string, admit AdmitDownload, record *DownloadRecord) error {
	if admit == nil {
		return errors.New("a download destination needs a reviewer")
	}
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
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return err
		}
		content := &reviewContent{}
		result, err := fseffect.Replace(fseffect.ReplaceRequest{
			Location: fseffect.Location{Root: dir, Rel: candidate},
			Source:   io.TeeReader(src, content),
			Mode:     0o644,
			ReviewStaged: func(current fseffect.Target, copied fseffect.Result) error {
				if err := refuseExisting(current, copied); err != nil {
					return err
				}
				if err := admit(ctx, DownloadCandidate{
					Path: target, Bytes: copied.Bytes, SHA256: copied.SHA256, Content: content.bytes,
				}); err != nil {
					return errDownloadRefused{cause: err}
				}
				return nil
			},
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

// reviewContent keeps the copied bytes a review can show, and none of a larger file.
type reviewContent struct {
	bytes    []byte
	overflow bool
}

func (c *reviewContent) Write(p []byte) (int, error) {
	if c.overflow || len(c.bytes)+len(p) > sourceblob.MaxRevisionContentBytes {
		c.bytes, c.overflow = nil, true
		return len(p), nil
	}
	c.bytes = append(c.bytes, p...)
	return len(p), nil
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
