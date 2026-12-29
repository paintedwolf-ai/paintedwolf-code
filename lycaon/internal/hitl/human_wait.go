package hitl

import "context"

// HumanWaitObserver learns when work under a context waits on a person, so
// that time is not counted as the work running.
type HumanWaitObserver interface {
	// BeginHumanWait marks a wait's start; the returned func marks its end.
	BeginHumanWait() (end func())
}

type humanWaitKey struct{}

// WithHumanWaitObserver routes checkpoint waits under ctx to observer, as well
// as to any observer already watching ctx.
func WithHumanWaitObserver(ctx context.Context, observer HumanWaitObserver) context.Context {
	if outer, ok := ctx.Value(humanWaitKey{}).(HumanWaitObserver); ok {
		observer = nestedHumanWait{outer: outer, inner: observer}
	}
	return context.WithValue(ctx, humanWaitKey{}, observer)
}

type nestedHumanWait struct{ outer, inner HumanWaitObserver }

func (n nestedHumanWait) BeginHumanWait() func() {
	endOuter, endInner := n.outer.BeginHumanWait(), n.inner.BeginHumanWait()
	return func() {
		endInner()
		endOuter()
	}
}

func beginHumanWait(ctx context.Context) (end func()) {
	if observer, ok := ctx.Value(humanWaitKey{}).(HumanWaitObserver); ok && observer != nil {
		return observer.BeginHumanWait()
	}
	return func() {}
}
