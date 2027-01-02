package personwait

import "context"

// Observer learns when work under a context waits on a person, so
// that time is not counted as the work running.
type Observer interface {
	// BeginHumanWait marks a wait's start; the returned func marks its end.
	BeginHumanWait() (end func())
}

type observerKey struct{}

// WithObserver routes checkpoint waits under ctx to observer, as well
// as to any observer already watching ctx.
func WithObserver(ctx context.Context, observer Observer) context.Context {
	if outer, ok := ctx.Value(observerKey{}).(Observer); ok {
		observer = nested{outer: outer, inner: observer}
	}
	return context.WithValue(ctx, observerKey{}, observer)
}

type nested struct{ outer, inner Observer }

func (n nested) BeginHumanWait() func() {
	endOuter, endInner := n.outer.BeginHumanWait(), n.inner.BeginHumanWait()
	return func() {
		endInner()
		endOuter()
	}
}

// Begin marks that ctx's work waits on a person until end is called.
func Begin(ctx context.Context) (end func()) {
	if observer := From(ctx); observer != nil {
		return observer.BeginHumanWait()
	}
	return func() {}
}

// From is what watches ctx for waits on a person, or nil. It lets work that
// leaves ctx, such as a launched process, still report to it.
func From(ctx context.Context) Observer {
	observer, _ := ctx.Value(observerKey{}).(Observer)
	return observer
}
