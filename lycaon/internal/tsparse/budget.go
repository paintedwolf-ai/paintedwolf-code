package tsparse

import (
	"context"
	"errors"
	"time"

	"github.com/odvcencio/gotreesitter"
)

type budgetKey struct{}

type budget struct {
	limit time.Duration
	start time.Time
}

// errBudget ends a context whose file has taken its time.
var errBudget = errors.New("the time for one file is used up")

// WithBudget returns a context that ends when the time for one file is used up.
// Everything done to read the file counts in it: a budget that ctx already has
// stays. The tables of lang are shared by all files, so they are loaded before.
// Call stop when the file has been read.
func WithBudget(ctx context.Context, lang *gotreesitter.Language, purpose Purpose) (within context.Context, stop context.CancelFunc, err error) {
	loadTables(lang)
	if budgetOf(ctx).limit > 0 {
		return ctx, func() {}, nil
	}
	cfg, err := LoadConfig()
	if err != nil {
		return nil, nil, newFailure(lang, nil, "configuration", 0, err)
	}
	limit, err := cfg.timeout(purpose)
	if err != nil {
		return nil, nil, newFailure(lang, nil, "configuration", 0, err)
	}
	within, stop = context.WithTimeoutCause(ctx, limit, errBudget)
	return context.WithValue(within, budgetKey{}, budget{limit: limit, start: time.Now()}), stop, nil
}

func loadTables(lang *gotreesitter.Language) {
	if lang != nil {
		lang.LexAsciiTable()
		lang.KeywordLexAsciiTable()
		lang.LexModeStarts()
	}
}

func budgetOf(ctx context.Context) budget {
	own, _ := ctx.Value(budgetKey{}).(budget)
	return own
}

// contextStop says why ctx ended.
func contextStop(ctx context.Context) (string, error) {
	cause := context.Cause(ctx)
	if errors.Is(cause, errBudget) {
		return string(gotreesitter.ParseStopTimeout), cause
	}
	if !errors.Is(cause, ctx.Err()) {
		cause = errors.Join(ctx.Err(), cause)
	}
	if ctx.Err() == context.DeadlineExceeded {
		return ReasonDeadline, cause
	}
	return ReasonCanceled, cause
}
