package recordrelations

import (
	"context"
	"sync"
)

type outlookKey struct{}

// Outlook collects, for one statement, what its readers know of later rows.
type Outlook struct {
	mu      sync.Mutex
	final   map[Name]bool
	unbound map[Name]string
}

// WithOutlook lets the readers of a statement say whether what they read can
// still change.
func WithOutlook(ctx context.Context) (context.Context, *Outlook) {
	o := &Outlook{}
	return context.WithValue(ctx, outlookKey{}, o), o
}

// ReportFinal says whether what was just read of a relation is final. One read
// that is not speaks for all.
func ReportFinal(ctx context.Context, name Name, final bool) {
	reportOutlook(ctx, func(o *Outlook) {
		before, read := o.final[name]
		o.final[name] = final && (before || !read)
	})
}

// ReportUnbound says that a read names, in column, something that is not there
// and never will be.
func ReportUnbound(ctx context.Context, name Name, column string) {
	reportOutlook(ctx, func(o *Outlook) { o.unbound[name] = column })
}

func reportOutlook(ctx context.Context, report func(*Outlook)) {
	o, ok := ctx.Value(outlookKey{}).(*Outlook)
	if !ok {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.final == nil {
		o.final, o.unbound = map[Name]bool{}, map[Name]string{}
	}
	report(o)
}

// Restart forgets what earlier reads reported.
func (o *Outlook) Restart() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.final, o.unbound = nil, nil
}

// Final reports whether all of the named relations were read and are final.
func (o *Outlook) Final(names []Name) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, name := range names {
		if !o.final[name] {
			return false
		}
	}
	return len(names) > 0
}

// Unbound returns the first of the named relations whose read names something
// that is not there, and the column that names it.
func (o *Outlook) Unbound(names []Name) (relation Name, column string, ok bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, name := range names {
		if column, ok := o.unbound[name]; ok {
			return name, column, true
		}
	}
	return "", "", false
}
