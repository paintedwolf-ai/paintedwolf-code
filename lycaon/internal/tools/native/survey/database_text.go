package survey

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// databaseCapture pins what one file is: its path, size and digest. The bytes
// are held only while there is room, and are read again when they are needed.
type databaseCapture struct {
	file      graph.File
	text      string
	header    []byte
	oversized bool
	// seen, when known, proves the bytes unchanged for as long as it is equal.
	seen fspath.FileObservation
	// work is the working memory that reading the file takes.
	work int64
	// blob names the bytes in the repository when they come from a commit.
	blob  string
	close func()
}

func (c *databaseCapture) drop() {
	if c.close != nil {
		c.close()
	}
	c.text, c.header, c.close = "", nil, nil
}

// heldText is everything a live view and its history hold in the program's
// state account. All of it can be made again, so it leaves whenever a read
// needs the room, and no answer depends on what earlier queries left here.
type heldText struct {
	mu     sync.Mutex
	memory *toolcontract.ProgramMemory
	items  []*databaseCapture
	// others drop what is not file text, and report whether they held any.
	others []func() bool
}

// room retries read for as long as dropping something can help it. Callers
// hold mu. The newest text goes first: files are read in listing order, so the
// oldest is wanted again soonest.
func (h *heldText) room(read func() error) error {
	for n := 1; ; n *= 2 {
		err := read()
		var full *toolcontract.ProgramMemoryLimitError
		if !errors.As(err, &full) || full.LimitID != toolcontract.MemoryAccountLimitID(toolcontract.MemoryAccountState) || !h.free(n) {
			return err
		}
	}
}

func (h *heldText) free(n int) bool {
	freed := false
	for n > 0 && len(h.items) > 0 {
		last := h.items[len(h.items)-1]
		h.items = h.items[:len(h.items)-1]
		if last.close != nil {
			last.drop()
			freed = true
			n--
		}
	}
	for _, drop := range h.others {
		if freed {
			break
		}
		freed = drop()
	}
	return freed
}

// keep holds an item's bytes unless that leaves the rest of the program less
// than half of the account.
func (h *heldText) keep(item *databaseCapture) {
	if h.memory != nil {
		if account := h.memory.BatchStateCapacity(); account.Held > account.Maximum/2 {
			item.drop()
			return
		}
	}
	h.items = append(h.items, item)
}

func (h *heldText) drop(items map[string]*databaseCapture) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, item := range items {
		item.drop()
	}
	h.items = slices.DeleteFunc(h.items, func(item *databaseCapture) bool { return item.close == nil })
}

func (v *DatabaseView) heldText() *heldText {
	if v.held == nil {
		v.held = &heldText{memory: v.Memory}
		v.held.others = []func() bool{v.module.forget}
	}
	return v.held
}

// captureHeld reads one file, making room for it when the account is full.
func (v *DatabaseView) captureHeld(ctx context.Context, name string) (*databaseCapture, error) {
	h := v.heldText()
	h.mu.Lock()
	defer h.mu.Unlock()
	item, err := v.captureLocked(ctx, name)
	if err != nil {
		return nil, err
	}
	h.keep(item)
	return item, nil
}

func (v *DatabaseView) captureLocked(ctx context.Context, name string) (*databaseCapture, error) {
	var item databaseCapture
	err := v.heldText().room(func() (err error) {
		item, err = v.capture(ctx, name, v.draftsAtPin[name])
		return err
	})
	return &item, err
}

// load returns a pinned file's text, or its first bytes when it is oversized.
// Bytes that were not kept are read again and must be the ones pinned. Memory
// for that is admitted even when they were kept, so both cost a query the same.
func (h *heldText) load(ctx context.Context, item *databaseCapture, again func() (*databaseCapture, error)) (string, []byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.memory != nil && item.work > 0 {
		admitted, err := projectpaths.DatabaseBudget{Memory: h.memory}.Reserve(ctx, "", item.work)
		if err != nil {
			return "", nil, err
		}
		admitted()
	}
	if item.close == nil {
		fresh, err := again()
		if err != nil {
			return "", nil, rereadError(ctx, err)
		}
		if fresh.file != item.file || fresh.oversized != item.oversized {
			fresh.drop()
			return "", nil, graph.ErrSourceChanged
		}
		item.text, item.header, item.close = fresh.text, fresh.header, fresh.close
		text, header := item.text, item.header
		h.keep(item)
		return text, header, nil
	}
	return item.text, item.header, nil
}

func rereadError(ctx context.Context, err error) error {
	var full *toolcontract.ProgramMemoryLimitError
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &full):
		return errors.Join(graph.ErrLimit, err)
	case errors.Is(err, graph.ErrRevoked):
		return err
	default:
		return graph.ErrSourceChanged
	}
}
