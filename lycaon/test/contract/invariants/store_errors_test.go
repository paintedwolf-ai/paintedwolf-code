package invariants_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

// Calls marked "lost" lose the error of a store; every other call passes it
// on or answers it as an error.
const storeErrorSource = `package rows

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
)

var ErrNotFound = errors.New("no such row")

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type Store struct{ db querier }

type Reader interface {
	Limit(ctx context.Context) (int, error)
}

func (s Store) Limit(ctx context.Context) (int, error) {
	var limit int
	err := s.db.QueryRowContext(ctx, "select 1").Scan(&limit)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("read limit: %w", err)
	}
	return limit, nil
}

type unread struct{ cause error }

func (u *unread) Error() string { return "not read: " + u.cause.Error() }

type service struct {
	rows  Reader
	limit func(context.Context) (int, error)
	last  error
}

func newService(store Store) *service { return &service{rows: store, limit: store.Limit} }

func missing(err error) bool { return errors.Is(err, ErrNotFound) }

func (s *service) note(err error) { slog.Error("read", "err", err) }

func (s *service) passes(ctx context.Context) (int, error) {
	limit, err := s.rows.Limit(ctx)
	if missing(err) {
		return 0, nil
	}
	if err != nil {
		return 0, &unread{cause: err}
	}
	return limit, nil
}

func (s *service) keeps(ctx context.Context) {
	_, err := s.rows.Limit(ctx)
	s.last = err
}

func (s *service) holds(ctx context.Context) bool {
	limit, err := s.passes(ctx)
	if err != nil {
		return true
	}
	return limit > 0
}

func (s *service) refuses(ctx context.Context) error {
	if _, err := s.passes(ctx); err != nil {
		return errors.New("the limit is not known")
	}
	return nil
}

func (s *service) none(ctx context.Context) int {
	limit, err := s.passes(ctx) // lost
	if err != nil {
		s.note(err)
		return 0
	}
	return limit
}

func (s *service) noneOfTwo(ctx context.Context, off bool) (bool, error) {
	limit, err := s.limit(ctx) // lost
	if err != nil || off {
		return false, nil
	}
	return limit > 0, nil
}

func (s *service) onlyMissing(ctx context.Context) int {
	limit, err := s.rows.Limit(ctx) // lost
	if missing(err) {
		return -1
	}
	return limit
}

func (s *service) wider(ctx context.Context, fallback int) int {
	limit, err := s.rows.Limit(ctx) // lost
	if err != nil {
		return fallback
	}
	return limit
}

func (s *service) skips(ctx context.Context) (total int) {
	for range 3 {
		limit, err := s.rows.Limit(ctx) // lost
		if err != nil {
			continue
		}
		total += limit
	}
	return total
}

func (s *service) unasked(ctx context.Context) int {
	limit, _ := s.rows.Limit(ctx) // lost
	return limit
}

func exists(path string) bool {
	_, err := os.Stat(path) // lost
	return err == nil
}

func dropped(path string) {
	_ = os.Remove(path) // lost
}

func inside(ctx context.Context, do func(context.Context) error) error { return do(ctx) }

func (s *service) closure(ctx context.Context) {
	_ = inside(ctx, func(ctx context.Context) error { // lost
		_, err := s.rows.Limit(ctx)
		return err
	})
	_ = inside(ctx, func(context.Context) error { return errors.New("not a store") })
}

type view struct{ status string }

func (s *service) shown(ctx context.Context) view {
	var out view
	if _, err := s.rows.Limit(ctx); err != nil {
		out.status = "unavailable"
		return out
	}
	return out
}

func code(err error) int {
	if missing(err) {
		return 404
	}
	return 500
}

func (s *service) status(ctx context.Context) int {
	if _, err := s.rows.Limit(ctx); err != nil {
		return code(err)
	}
	return 200
}

func handle(w http.ResponseWriter, _ *http.Request) {
	if _, err := os.Stat("file"); err != nil {
		http.Error(w, "not available", http.StatusServiceUnavailable)
		return
	}
}

func number(raw string) int {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return n
}
`

func TestStoreErrorsAreNotAnswers(t *testing.T) {
	const file = "internal/db/rows.go"
	rule := invariantstest.Rule(t, failclosed.Family, "store-errors-are-not-answers")
	res := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{"lycaon/" + file: storeErrorSource}), invariantstest.Bare(rule))
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	var want, got []int
	for i, line := range strings.Split(storeErrorSource, "\n") {
		if strings.HasSuffix(line, "// lost") {
			want = append(want, i+1)
		}
	}
	for _, found := range res.Violations {
		if found.Line > 0 {
			got = append(got, found.Line)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("lost errors at lines %v, want %v\n%s", got, want, res)
	}
}
