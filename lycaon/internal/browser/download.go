package browser

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/lycaon/lycaon/internal/fspath"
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

// publishFile puts reviewed bytes into place. A test stands in what another
// program or the filesystem does at that moment.
var publishFile = fseffect.Replace

// DownloadRecord describes one attachment the page asked the browser to save.
// Path is inside the chosen destination. The whole file is there when State is
// completed, and part of it when State is incomplete and Path is set.
type DownloadRecord struct {
	URL               string `json:"url,omitempty"`
	SuggestedFilename string `json:"suggested_filename,omitempty"`
	State             string `json:"state"`
	Path              string `json:"path,omitempty"`
	Bytes             int64  `json:"bytes,omitempty"`
	SHA256            string `json:"sha256,omitempty"`
	// Refusal is why the caller did not admit a denied attachment. Path then
	// names where the attachment would have been saved.
	Refusal error `json:"-"`
	// Publication is how far saving a completed attachment got. Its file is in
	// place even when a later step failed.
	Publication fseffect.PublicationState `json:"-"`
	// Failure is why an incomplete file was left at Path.
	Failure error `json:"-"`
}

// DownloadCandidate is one completed attachment at the path it is about to take.
type DownloadCandidate struct {
	Path   string
	Bytes  int64
	SHA256 string
	// Content is empty when the attachment is larger than the review has room for.
	Content []byte
}

// AdmitDownloads decides which attachments may appear at their final paths. It
// returns one outcome for each file; an error leaves that file out.
type AdmitDownloads func(ctx context.Context, files []DownloadCandidate) []error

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
	admit   AdmitDownloads
	frame   proto.PageFrameID
	mu      sync.Mutex
	entries []*downloadEntry
	changed chan struct{}
}

// watchDownloads listens for the page's lifetime, or until ctx ends.
//
//nolint:contextcheck // Download events follow the page lifetime, bounded by the request.
func watchDownloads(ctx context.Context, page *rod.Page, staging, dir string, admit AdmitDownloads) *pageDownloads {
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

// takenDownloads are a finished drive's attachments, independent of the page and
// the browser that made them. Completed files rest in a host-owned folder and
// are opened only when inspected or published, so waiting for a person holds no
// open file descriptors.
type takenDownloads struct {
	dir     string
	admit   AdmitDownloads
	records []DownloadRecord
	holdDir string
	// files maps record index to its held filename inside holdDir.
	files map[int]string
}

const heldDownloadsDirName = "held-downloads"

func clearHeldDownloads(parent string) {
	if strings.TrimSpace(parent) == "" {
		return
	}
	_ = os.RemoveAll(filepath.Join(parent, heldDownloadsDirName))
}

func heldDownloadsVolumeRoot(staging string) string {
	profileDir := filepath.Dir(filepath.Clean(staging))
	if strings.HasPrefix(filepath.Base(profileDir), "profile-") {
		return filepath.Dir(profileDir)
	}
	return profileDir
}

// take detaches the attachments from staging. The page can end afterwards.
func (d *pageDownloads) take() *takenDownloads {
	d.mu.Lock()
	snapshot := make([]downloadEntry, len(d.entries))
	for i, entry := range d.entries {
		// A late event finds nothing left to report on.
		entry.done = true
		snapshot[i] = *entry
	}
	staging, dir, admit := d.staging, d.dir, d.admit
	d.mu.Unlock()

	taken := &takenDownloads{dir: dir, admit: admit, files: map[int]string{}}
	var volumeRoot, holdRoot string
	var holdDirErr error
	if staging != "" {
		volumeRoot = heldDownloadsVolumeRoot(staging)
		holdRoot = filepath.Join(volumeRoot, heldDownloadsDirName)
	}
	for i, entry := range snapshot {
		record := entry.record
		if staging != "" {
			staged := filepath.Join(staging, entry.guid)
			if record.State == DownloadCompleted {
				if taken.holdDir == "" && holdDirErr == nil {
					if err := os.MkdirAll(holdRoot, 0o700); err != nil {
						holdDirErr = err
					} else if hd, err := os.MkdirTemp(holdRoot, "hold-*"); err != nil {
						holdDirErr = err
					} else {
						taken.holdDir = hd
					}
				}
				if holdDirErr != nil {
					record.State = DownloadPending
					record.Failure = fmt.Errorf("hold download %s: %w", safeDownloadName(record.SuggestedFilename), holdDirErr)
				} else {
					dest := filepath.Join(taken.holdDir, fmt.Sprintf("%d", i))
					if err := moveDownloadToHold(volumeRoot, staged, dest); err != nil {
						record.State = DownloadPending
						record.Failure = fmt.Errorf("hold download %s: %w", safeDownloadName(record.SuggestedFilename), err)
					} else {
						taken.files[i] = dest
					}
				}
			}
			_ = os.Remove(staged)
		}
		taken.records = append(taken.records, record)
	}
	return taken
}

func moveDownloadToHold(volumeRoot, staged, dest string) error {
	fromRel, err := filepath.Rel(volumeRoot, staged)
	if err != nil {
		return err
	}
	toRel, err := filepath.Rel(volumeRoot, dest)
	if err != nil {
		return err
	}
	return fseffect.Rename(volumeRoot, fromRel, toRel)
}

func (t *takenDownloads) close() {
	if t.holdDir != "" {
		_ = os.RemoveAll(t.holdDir)
		t.holdDir = ""
	}
}

func (t *takenDownloads) completedNames() []string {
	var names []string
	for i := range t.records {
		if t.files[i] == "" {
			continue
		}
		names = append(names, safeDownloadName(t.records[i].SuggestedFilename))
	}
	return names
}

// publish reviews all completed attachments at the paths they are about to take,
// then saves the admitted ones. Nothing is written into the destination before.
func (t *takenDownloads) publish(ctx context.Context) []DownloadRecord {
	open := make([]int, 0, len(t.files))
	for i := range t.records {
		if t.files[i] != "" {
			open = append(open, i)
		}
	}
	if len(open) == 0 {
		return t.records
	}
	folder, err := fspath.EntryIdentity(t.dir + string(filepath.Separator) + ".")
	if err != nil || t.admit == nil {
		for _, i := range open {
			t.records[i].State = DownloadCanceled
		}
		return t.records
	}
	// A name another program takes during the review moves that file to a new
	// path, which is reviewed again.
	for len(open) > 0 {
		var files []DownloadCandidate
		open, files = t.place(open)
		if len(open) == 0 {
			break
		}
		outcomes := t.admit(ctx, files)
		var again []int
		for n, i := range open {
			record := &t.records[i]
			switch refusal := outcomes[n]; {
			case ctx.Err() != nil:
				record.State = DownloadCanceled
			case refusal != nil:
				record.State, record.Path, record.Refusal = DownloadDenied, files[n].Path, refusal
			default:
				published, err := saveDownload(t.dir, folder, t.files[i], files[n])
				switch {
				case published.Committed():
					record.Path, record.Bytes, record.SHA256 = files[n].Path, files[n].Bytes, files[n].SHA256
					record.Publication = published
				case published == fseffect.PublicationIncomplete:
					record.State, record.Path = DownloadPending, files[n].Path
					record.Publication, record.Failure = published, err
				case errors.Is(err, os.ErrExist):
					again = append(again, i)
				default:
					record.State = DownloadCanceled
				}
			}
		}
		open = again
	}
	return t.records
}

// place gives each attachment a free name in the destination, distinct from the
// others, and describes it for review. The review's content limit is shared.
func (t *takenDownloads) place(open []int) ([]int, []DownloadCandidate) {
	var placed []int
	var files []DownloadCandidate
	names, room := map[string]bool{}, sourceblob.MaxRevisionContentBytes
	for _, i := range open {
		file, err := describeDownload(t.files[i], room)
		if err == nil {
			file.Path, err = freeDownloadPath(t.dir, t.records[i].SuggestedFilename, names)
		}
		if err != nil {
			t.records[i].State = DownloadCanceled
			continue
		}
		room -= len(file.Content)
		placed, files = append(placed, i), append(files, file)
	}
	return placed, files
}

// freeDownloadPath returns the first name in dir that neither a file nor an
// earlier attachment has. Names that differ only in case count as the same,
// because some filesystems hold one of them.
func freeDownloadPath(dir, suggested string, names map[string]bool) (string, error) {
	name := safeDownloadName(suggested)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := range 100 {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		if names[strings.ToLower(candidate)] {
			continue
		}
		path := filepath.Join(dir, candidate)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			names[strings.ToLower(candidate)] = true
			return path, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", os.ErrExist
}

// describeDownload reads an attachment's identity, and its content when that fits in room.
func describeDownload(heldPath string, room int) (DownloadCandidate, error) {
	file, err := os.Open(heldPath)
	if err != nil {
		return DownloadCandidate{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return DownloadCandidate{}, err
	}
	hash := sha256.New()
	var content bytes.Buffer
	var sink io.Writer = hash
	if info.Size() <= int64(room) {
		sink = io.MultiWriter(hash, &content)
	}
	size, err := io.Copy(sink, io.LimitReader(file, info.Size()))
	if err != nil {
		return DownloadCandidate{}, err
	}
	return DownloadCandidate{Bytes: size, SHA256: hex.EncodeToString(hash.Sum(nil)), Content: content.Bytes()}, nil
}

// saveDownload writes the reviewed bytes at the reviewed path, in the folder that
// was reviewed. It never replaces a file: a taken name returns os.ErrExist.
func saveDownload(dir, folder, heldPath string, reviewed DownloadCandidate) (fseffect.PublicationState, error) {
	file, err := os.Open(heldPath)
	if err != nil {
		return fseffect.PublicationNotCommitted, err
	}
	defer func() { _ = file.Close() }()
	result, err := publishFile(fseffect.ReplaceRequest{
		Location:               fseffect.Location{Root: dir, Rel: filepath.Base(reviewed.Path)},
		ExpectedParentIdentity: folder,
		Source:                 file,
		Mode:                   0o644,
		CreateOnly:             true,
		BeforeCommit: func(_ fseffect.Target, copied fseffect.Result) error {
			if copied.SHA256 != reviewed.SHA256 {
				return errors.New("the attachment changed after its review")
			}
			return nil
		},
	})
	return result.Publication, err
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
