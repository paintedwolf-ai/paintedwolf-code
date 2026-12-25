package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/hardening/hardeningtest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func verifyAdmissionError(err error) error {
	if kind := Kind(err); kind != Admission {
		return fmt.Errorf("got error kind %q (%w), want %q", kind, err, Admission)
	}
	return nil
}

func verifyFileRefusalError(err error) error {
	switch kind := Kind(err); kind {
	case Admission, AttachRefused, Unsupported, UnknownObject, Missing:
		return nil
	default:
		return fmt.Errorf("got error kind %q (%w), want admission/attach_refused/unsupported/unknown_object/missing", kind, err)
	}
}

func verifyMissingOrAdmissionError(err error) error {
	switch kind := Kind(err); kind {
	case UnknownObject, Missing, Admission, RecordsNotAvailable:
		return nil
	default:
		return fmt.Errorf("got error kind %q (%w), want unknown_object/missing/admission/records_not_available", kind, err)
	}
}

func isAttachStatement(stmt string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(stmt)), "ATTACH")
}

func statementTargetsRecordRelation(stmt string) bool {
	fields := strings.Fields(strings.TrimRight(stmt, ";"))
	for i := 0; i+1 < len(fields); i++ {
		if strings.EqualFold(fields[i], "FROM") {
			name := strings.Trim(fields[i+1], `"`+"'`[];")
			if _, after, ok := strings.Cut(name, "."); ok {
				name = strings.Trim(after, `"`+"'`[];")
			}
			_, ok := recordrelations.Lookup(name)
			return ok
		}
	}
	return false
}

// verifyNoReaderOrMissing also accepts a record relation without a reader,
// because these fixtures bind none.
func verifyNoReaderOrMissing(statement string, err error) error {
	if errors.Is(err, recordrelations.ErrNoReader) && statementTargetsRecordRelation(statement) {
		return nil
	}
	return verifyMissingOrAdmissionError(err)
}

type hardeningBroker struct{ recordsHost }

func (b hardeningBroker) Open(ctx context.Context, op string, ro bool) (*Lease, error) {
	l, err := b.recordsHost.Open(ctx, op, ro)
	if err != nil {
		return nil, fail(Missing, err.Error())
	}
	if l.Records && l.Reach == nil {
		l.Reach = &recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{}}
	}
	return l, nil
}

func TestF1F2RegisteredRoutesHardeningAndIsolation(t *testing.T) {
	tables, err := hardeningtest.InternalTablesFromStore(t.Context(), filepath.Join(t.TempDir(), "internal.db"))
	testutil.FailErr(t, "enumerate initialized internal store", err)

	reg := hardeningtest.NewRegistry()

	// Route 1: sqlite3 over real recordsHost{graphHost(t)} with real Guard and Budget.
	testutil.FailErr(t, "register sqlite3 route", reg.Register(hardeningtest.Route{
		ID: hardening.RouteSQLite3,
		Open: func(ctx context.Context) (*hardeningtest.LiveConnection, error) {
			h := graphHost(t)
			var out bytes.Buffer
			in := Invocation{
				Args:        []string{"-readonly", recordsPath},
				Broker:      hardeningBroker{recordsHost{h}},
				Budget:      h,
				OperationID: "hardening-sqlite3",
				Stdout:      &out,
				Stderr:      io.Discard,
			}
			s, err := openWorkspace(ctx, in, recordsPath, true)
			if err != nil {
				return nil, err
			}
			var lastStmt string
			return &hardeningtest.LiveConnection{
				Route:         hardening.RouteSQLite3,
				RawConn:       s.store.c,
				KnownGoodSQL:  "SELECT 19",
				WantKnownGood: "19\n",
				Eval: func(evalCtx context.Context, statement string) (string, error) {
					lastStmt = statement
					out.Reset()
					s.statements = 0
					err := s.script(evalCtx, strings.NewReader(statement))
					return out.String(), err
				},
				VerifyAdmission: verifyAdmissionError,
				VerifyFileRefusal: func(err error) error {
					if isAttachStatement(lastStmt) && Kind(err) == AttachRefused {
						return nil
					}
					return verifyFileRefusalError(err)
				},
				VerifyMissing: func(err error) error { return verifyNoReaderOrMissing(lastStmt, err) },
				Close:         func() error { return s.close(context.WithoutCancel(ctx)) },
			}, nil
		},
	}))

	// Python guests and saved views both run through OpenReader.
	testutil.FailErr(t, "register python route", reg.Register(hardeningtest.Route{
		ID: hardening.RoutePython,
		Open: func(ctx context.Context) (*hardeningtest.LiveConnection, error) {
			h := graphHost(t)
			return readerConnection(ctx, hardening.RoutePython, recordsPath, hardeningBroker{recordsHost{h}}, h, "SELECT 19", "19\n")
		},
	}))
	testutil.FailErr(t, "register saved_view route", reg.Register(hardeningtest.Route{
		ID: hardening.RouteSavedView,
		Open: func(ctx context.Context) (*hardeningtest.LiveConnection, error) {
			h := graphHost(t)
			invoke(t, h, "seed-saved-view", 0, "", mainPath, "CREATE VIEW saved_calls AS SELECT caller FROM calls")
			return readerConnection(ctx, hardening.RouteSavedView, mainPath, h, h, "SELECT caller FROM saved_calls", "x\n")
		},
	}))

	routes, err := reg.RequireExactActive([]hardening.RouteID{hardening.RouteSQLite3, hardening.RouteSavedView})
	testutil.FailErr(t, "require exact active route coverage", err)

	for _, route := range routes {
		t.Run(string(route.ID), func(t *testing.T) {
			if err := hardeningtest.VerifyRoute(t.Context(), route, tables, t.TempDir()); err != nil {
				t.Fatalf("F1/F2 verification failed: %v", err)
			}
		})
	}
}

func readerConnection(ctx context.Context, route hardening.RouteID, path string, broker Broker, budget relation.Budget, good, want string) (*hardeningtest.LiveConnection, error) {
	r, err := OpenReader(ctx, Invocation{Args: []string{path}, Broker: broker, Budget: budget, OperationID: "hardening-" + string(route)})
	if err != nil {
		return nil, err
	}
	var lastStmt string
	return &hardeningtest.LiveConnection{
		Route:         route,
		RawConn:       r.s.store.c,
		KnownGoodSQL:  good,
		WantKnownGood: want,
		Eval: func(_ context.Context, statement string) (string, error) {
			lastStmt = statement
			r.s.statements = 0
			c, err := r.Execute(statement, Parameters{})
			if err != nil {
				return "", err
			}
			defer func() { _ = c.Close() }()
			var buf strings.Builder
			for {
				row, err := c.Next()
				if err != nil {
					return buf.String(), err
				}
				if row == nil {
					return buf.String(), nil
				}
				parts := make([]string, len(row))
				for i, v := range row {
					parts[i] = fmt.Sprint(v)
				}
				buf.WriteString(strings.Join(parts, "|"))
				buf.WriteByte('\n')
			}
		},
		VerifyAdmission: verifyAdmissionError,
		VerifyFileRefusal: func(err error) error {
			if isAttachStatement(lastStmt) && Kind(err) == AttachRefused {
				return nil
			}
			return verifyFileRefusalError(err)
		},
		VerifyMissing: func(err error) error { return verifyNoReaderOrMissing(lastStmt, err) },
		Close:         r.Close,
	}, nil
}
