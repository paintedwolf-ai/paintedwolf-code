package recordrelations

import (
	"context"
	"sync"
)

type finalityKey struct{}

// Finality collects, for one statement, which relations can give it no other
// rows later. A nil Finality collects nothing.
type Finality struct {
	mu    sync.Mutex
	final map[Name]bool
}

// WithFinality lets the readers of a statement say that what they read is final.
func WithFinality(ctx context.Context) (context.Context, *Finality) {
	f := &Finality{}
	return context.WithValue(ctx, finalityKey{}, f), f
}

// ReportFinality says whether what was just read of a relation can still change.
// One read of it that can speaks for all.
func ReportFinality(ctx context.Context, name Name, final bool) {
	f, ok := ctx.Value(finalityKey{}).(*Finality)
	if !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.final == nil {
		f.final = map[Name]bool{}
	}
	before, read := f.final[name]
	f.final[name] = final && (before || !read)
}

// Restart forgets what earlier reads reported.
func (f *Finality) Restart() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.final = nil
}

// Every reports whether all of the named relations were read and are final.
func (f *Finality) Every(names []Name) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, name := range names {
		if !f.final[name] {
			return false
		}
	}
	return len(names) > 0
}
