package recordrelations

import "context"

// statement holds what the relations read by one SQL statement share. A
// statement reads its relations one at a time, so it needs no lock.
type statement struct {
	shared   map[any]any
	releases []func()
}

type statementKey struct{}

// WithStatement returns the context one statement's readers receive, and the
// function that releases what they shared once the statement ends.
func WithStatement(ctx context.Context) (context.Context, func()) {
	s := &statement{shared: map[any]any{}}
	return context.WithValue(ctx, statementKey{}, s), func() {
		for i := len(s.releases) - 1; i >= 0; i-- {
			s.releases[i]()
		}
		s.shared, s.releases = map[any]any{}, nil
	}
}

// Shared returns the statement's value for key, opening it on first use. The
// statement releases it. Outside a statement the caller does, through the
// returned function.
func Shared[T any](ctx context.Context, key any, open func(context.Context) (T, func(), error)) (T, func(), error) {
	s, ok := ctx.Value(statementKey{}).(*statement)
	if !ok {
		return open(ctx)
	}
	if value, ok := s.shared[key].(T); ok {
		return value, func() {}, nil
	}
	value, release, err := open(ctx)
	if err != nil {
		return value, func() {}, err
	}
	s.shared[key], s.releases = value, append(s.releases, release)
	return value, func() {}, nil
}
