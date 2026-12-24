package command

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/sandbox"
)

func (r *programRun) lookupCustodyURLs(ctx context.Context, normPaths []string) ([]string, error) {
	if len(normPaths) == 0 {
		return nil, nil
	}
	stored, err := r.storedCustody(ctx)
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, p := range normPaths {
		urls = appendUniqueProvenanceStrings(urls, r.provenance.origins.of(p, stored)...)
	}
	return urls, nil
}

// storedCustody reads what the session and its chat had recorded about files.
func (r *programRun) storedCustody(ctx context.Context) (evidence.CustodyLookup, error) {
	return r.storedCustodyFrom(ctx, r.custody)
}

func (r *programRun) storedCustodyFrom(ctx context.Context, store programCustodyReader) (evidence.CustodyLookup, error) {
	var lookups []evidence.CustodyLookup
	for _, id := range slices.Compact([]string{r.tc.Identity.SessionID, r.tc.ChatSessionID()}) {
		if id == "" || store == nil {
			continue
		}
		lookup, err := store.ExternalCustody(ctx, id, r.projectDir())
		if err != nil {
			return nil, err
		}
		lookups = append(lookups, lookup)
	}
	return func(path string) []string {
		var urls []string
		for _, lookup := range lookups {
			urls = appendUniqueProvenanceStrings(urls, lookup(path)...)
		}
		return urls
	}, nil
}

// originFollower follows the origin of files through one command. The stored
// record is read once.
type originFollower struct {
	run     *programRun
	ctx     context.Context
	tracker *opProvenanceTracker
	stored  func() (evidence.CustodyLookup, error)
}

func (r *programRun) followOrigins(ctx context.Context, tracker *opProvenanceTracker) *originFollower {
	return &originFollower{run: r, ctx: ctx, tracker: tracker, stored: sync.OnceValues(func() (evidence.CustodyLookup, error) { return r.storedCustody(ctx) })}
}

// BeginDerivation gives the files made what their sources had before.
func (f *originFollower) BeginDerivation(derivation evidence.FileDerivation) (func(made ...evidence.DerivedFile), error) {
	r := f.run
	stored, err := f.stored()
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, path := range derivation.Sources {
		source := r.normalizeProvenancePath("", path)
		f.tracker.addReadPath(source)
		urls = appendUniqueProvenanceStrings(urls, r.provenance.origins.of(source, stored)...)
	}
	return func(made ...evidence.DerivedFile) {
		for _, file := range made {
			path := r.normalizeProvenancePath("", file.Path)
			if derivation.Rewrites {
				r.provenance.origins.replace(path, urls, file.Folder)
			} else {
				r.provenance.origins.add(path, urls, file.Folder)
			}
		}
	}, nil
}

// BeginTransfer gives the files at the destination what they had at the source.
func (f *originFollower) BeginTransfer(transfer evidence.FileTransfer) (func(done ...evidence.FileTransfer), error) {
	r := f.run
	stored, err := f.stored()
	if err != nil {
		return nil, err
	}
	items, err := transferredItems(f.ctx, transfer)
	if err != nil {
		return nil, err
	}
	origin := func(path string) []string {
		return r.provenance.origins.of(r.normalizeProvenancePath("", path), stored)
	}
	for i, item := range items {
		items[i].origin = origin(item.from)
		if item.content != "" {
			items[i].origin = appendUniqueProvenanceStrings(items[i].origin, origin(item.content)...)
		}
	}
	return func(done ...evidence.FileTransfer) {
		moved := r.recordRemovedItems(items)
		reachItems(items, done)
		for _, item := range items {
			// A folder that was there before keeps its own origin.
			if !item.reached || (item.folder && !item.fresh && !moved) {
				continue
			}
			if !slices.Equal(origin(item.to), item.origin) {
				r.provenance.origins.replace(r.normalizeProvenancePath("", item.to), item.origin, item.folder)
			}
		}
	}, nil
}

// recordRemovedItems ends the origins of paths that are gone, and reports
// whether the whole source is. The topmost of them stands for what it held.
func (r *programRun) recordRemovedItems(items []transferredItem) bool {
	whole := false
	for i := 0; i < len(items); {
		if _, err := os.Lstat(items[i].from); !errors.Is(err, fs.ErrNotExist) {
			i++
			continue
		}
		end := i + heldItems(items[i:])
		if slices.ContainsFunc(items[i:end], func(item transferredItem) bool { return len(item.origin) > 0 }) {
			r.provenance.origins.replace(r.normalizeProvenancePath("", items[i].from), nil, items[i].folder)
		}
		whole = whole || i == 0
		i = end
	}
	return whole
}

// transferredItem is a file or folder at the source and its place at the destination.
type transferredItem struct {
	from, to string
	folder   bool
	content  string // a link's target, which gives a copy its content
	fresh    bool   // nothing was at to before the transfer
	origin   []string
	reached  bool // the transfer put it, or something in it, at to
}

// transferredItems lists the source and all it holds, each folder right before
// its content.
func transferredItems(ctx context.Context, transfer evidence.FileTransfer) ([]transferredItem, error) {
	source, err := os.Lstat(transfer.From)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // The operation reports a missing source in its own words.
	}
	if err != nil {
		return nil, err
	}
	items := []transferredItem{newTransferredItem(transfer, ".", source.Mode())}
	if !source.IsDir() {
		return items, nil
	}
	options := sandbox.HumanFilesSurveyOptions()
	options.OnReadError = func(_ string, err error) error { return err }
	err = sandbox.SurveyWalk(ctx, transfer.From, options, func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		items = append(items, newTransferredItem(transfer, entry.Rel, entry.DirEntry.Type()))
		return sandbox.SurveyContinue, nil
	})
	return items, err
}

func newTransferredItem(transfer evidence.FileTransfer, rel string, mode fs.FileMode) transferredItem {
	item := transferredItem{from: filepath.Join(transfer.From, rel), folder: mode.IsDir()}
	if transfer.To != "" {
		item.to = filepath.Join(transfer.To, rel)
		_, err := os.Lstat(item.to)
		item.fresh = errors.Is(err, fs.ErrNotExist)
	}
	if mode&fs.ModeSymlink != 0 {
		item.content, _ = filepath.EvalSymlinks(item.from) // A dangling link has no content.
	}
	return item
}

// heldItems counts the first item and everything in it.
func heldItems(items []transferredItem) int {
	n := 1
	for n < len(items) && strings.HasPrefix(items[n].from, items[0].from+string(filepath.Separator)) {
		n++
	}
	return n
}

// reachItems marks what the finished transfers put in place.
func reachItems(items []transferredItem, done []evidence.FileTransfer) {
	at := make(map[string]int, len(items))
	for i, item := range items {
		at[item.from] = i
	}
	for _, made := range done {
		first, ok := at[made.From]
		if !ok {
			continue
		}
		end := first + heldItems(items[first:])
		for i := first; i < end; i++ {
			items[i].to, items[i].reached = filepath.Join(made.To, strings.TrimPrefix(items[i].from, made.From)), true
		}
		for dir := filepath.Dir(made.From); ; dir = filepath.Dir(dir) {
			i, inside := at[dir]
			if !inside || items[i].reached {
				break
			}
			items[i].reached = true
		}
	}
}
