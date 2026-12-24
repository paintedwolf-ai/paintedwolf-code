package search

import (
	"context"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const tagEntryOverheadBytes int64 = 128

// tagEntryBytes estimates the logical working memory footprint of one tagEntry.
func tagEntryBytes(e tagEntry) int64 {
	n := tagEntryOverheadBytes + int64(len(e.Name)+len(e.File)+len(e.Address)+len(e.Kind))
	for _, f := range e.Fields {
		n += 32 + int64(len(f.Key)+len(f.Value))
	}
	return n
}

// rtMemoryLedger meters working-memory allocations against ProgramMemory before
// growth and guarantees every reservation is released on exit.
type rtMemoryLedger struct {
	ctx      context.Context
	mem      *toolcontract.ProgramMemory
	releases []func()
}

func newRTMemoryLedger(ctx context.Context, mem *toolcontract.ProgramMemory) *rtMemoryLedger {
	return &rtMemoryLedger{ctx: ctx, mem: mem}
}

// reserve admits n working bytes before growth.
func (l *rtMemoryLedger) reserve(n int64) (func(), error) {
	if n <= 0 {
		return func() {}, nil
	}
	rel, err := l.mem.Reserve(l.ctx, n)
	if err != nil {
		return nil, err
	}
	return rel, nil
}

// reserveHeld admits n working bytes held for the lifetime of the ledger.
func (l *rtMemoryLedger) reserveHeld(n int64) error {
	rel, err := l.reserve(n)
	if err != nil {
		return err
	}
	l.releases = append(l.releases, rel)
	return nil
}

func (l *rtMemoryLedger) close() {
	for i := len(l.releases) - 1; i >= 0; i-- {
		l.releases[i]()
	}
	l.releases = nil
}

// sortResources lets a sort use the program's working memory and its spills.
func (inv *invocation) sortResources() textutil.SortResources {
	return textutil.SortResources{
		Memory: inv.owners.Revisions.Memory, Admission: inv.owners.Admission, Spills: inv.owners.Spills, Limit: inv.owners.limit,
	}
}

func tagSortValues(compare func(a, b tagEntry) (int, error)) textutil.SortValues[tagEntry] {
	return textutil.SortValues[tagEntry]{
		Compare: compare,
		Size:    tagEntryBytes,
		Encode: func(dst []byte, entry tagEntry) ([]byte, error) {
			raw, err := literaljson.Marshal(entry)
			return append(dst, raw...), err
		},
		Decode: func(raw []byte) (entry tagEntry, err error) {
			err = json.Unmarshal(raw, &entry)
			return entry, err
		},
	}
}
