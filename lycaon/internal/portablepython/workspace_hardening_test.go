package portablepython

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/hardening/hardeningtest"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type hardeningTestRegistry struct {
	inv workspace.Inventory
}

func (r hardeningTestRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.inv)
}

type hardeningTestSource struct{}

func (hardeningTestSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{ID: "hardening", Tables: map[string][][]any{"snapshot": {{int64(1), "hardening", "visible", nil, int64(0)}}}}, nil
}

func (hardeningTestSource) Close() error { return nil }

func (hardeningTestSource) Reserve(_ context.Context, _ string, _ int64) (func(), error) {
	return func() {}, nil
}

func (hardeningTestSource) Admit(context.Context, pythonruntime.ReachedOperation) (pythonruntime.OperationDecision, error) {
	return pythonruntime.OperationDecision{}, nil
}

func (hardeningTestSource) RecordOutcome(context.Context, string, pythonruntime.OperationOutcome) {}

func verifyPythonAdmissionError(err error) error {
	if kind := shell.Kind(err); kind != shell.Admission {
		return fmt.Errorf("got error kind %q (%w), want %q", kind, err, shell.Admission)
	}
	return nil
}

func verifyPythonFileRefusalError(err error) error {
	if errors.Is(err, workspace.ErrUnavailable) {
		return nil
	}
	switch kind := shell.Kind(err); kind {
	case shell.Admission, shell.AttachRefused, shell.Unsupported, shell.UnknownObject, shell.Missing:
		return nil
	default:
		return fmt.Errorf("got error kind %q (%w), want admission/attach_refused/unsupported/unknown_object/missing/unavailable", kind, err)
	}
}

// verifyPythonMissingOrAdmissionError also accepts a record relation without a
// reader. Some share their name with an internal table, and these fixtures bind
// no readers.
func verifyPythonMissingOrAdmissionError(err error) error {
	if errors.Is(err, recordrelations.ErrNoReader) {
		return nil
	}
	switch kind := shell.Kind(err); kind {
	case shell.UnknownObject, shell.Missing, shell.Admission:
		return nil
	default:
		return fmt.Errorf("got error kind %q (%w), want unknown_object/missing/admission", kind, err)
	}
}

func newHardeningFixture(t *testing.T) (*workspace.Directory, *workspace.Frame, shell.Broker, string, string, workspace.Entry) {
	t.Helper()
	privateDir, mountDir := t.TempDir(), t.TempDir()
	reg := hardeningTestRegistry{inv: workspace.Inventory{
		Scope: workspace.Scope{Project: "hardening", Session: "combined", Actor: "coordinator"},
		Roots: []workspace.Root{{ID: "root-A", Label: "src", Authority: "v1", Visible: true}},
	}}
	dir := workspace.NewDirectory(privateDir, nil)
	frame, err := dir.Capture(t.Context(), reg, reg.inv.Scope)
	testutil.FailErr(t, "capture hardening frame", err)
	broker, err := frame.StoredBroker(mountDir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return hardeningTestSource{}, hardeningTestSource{}, nil
	})
	testutil.FailErr(t, "hardening broker", err)
	entry := frame.Entries()[0]
	return dir, frame, broker, filepath.Join(mountDir, entry.Name), filepath.Join(mountDir, workspace.RecordsName), entry
}

func formatReaderCursor(c *shell.Cursor) (string, error) {
	defer func() { _ = c.Close() }()
	var buf strings.Builder
	for {
		row, err := c.Next()
		if err != nil {
			return buf.String(), err
		}
		if row == nil {
			break
		}
		parts := make([]string, len(row))
		for i, v := range row {
			parts[i] = fmt.Sprint(v)
		}
		buf.WriteString(strings.Join(parts, "|"))
		buf.WriteByte('\n')
	}
	return buf.String(), nil
}

func openPythonHardeningRoute(t *testing.T, onExecute func(hardening.RouteID)) hardeningtest.Route {
	t.Helper()
	return hardeningtest.Route{
		ID: hardening.RoutePython,
		Open: func(ctx context.Context) (*hardeningtest.LiveConnection, error) {
			dir, frame, broker, operand, _, entry := newHardeningFixture(t)
			publicRoot := "$" + frame.Namespace() + "/" + entry.Name
			sess := newWorkspaceSession(ctx, Databases{
				Namespace: frame.Namespace(),
				Order:     []string{entry.Name},
				Roots:     map[string]string{entry.Name: operand},
				Writable:  map[string]bool{entry.Name: true},
				Broker:    broker,
				Budget:    hardeningTestSource{},
				Refusal:   func(err error) string { return string(shell.Kind(err)) },
				Validate: func(vctx context.Context, _ ...string) error {
					return frame.Guard(vctx, []string{entry.Key}, func() error { return nil })
				},
			}, pythonruntime.NewStopLatch(nil), hardeningTestSource{})
			if sess == nil {
				_ = dir.Close()
				return nil, errors.New("python hardening workspace session unavailable")
			}
			reply, _, err := sess.handle(workspaceRequestFrame{Action: "connect", Root: publicRoot})
			if err != nil {
				_, _, settleErr := sess.settleAll(context.WithoutCancel(ctx), false, nil)
				sess.cancel()
				_ = errors.Join(settleErr, dir.Close())
				return nil, err
			}
			connID := reply.Connection
			rawConn := sess.connections[connID].reader.Conn()
			evals := 0
			return &hardeningtest.LiveConnection{
				Route:         hardening.RoutePython,
				RawConn:       rawConn,
				KnownGoodSQL:  "SELECT 19",
				WantKnownGood: "19\n",
				Eval: func(_ context.Context, statement string) (string, error) {
					if onExecute != nil {
						onExecute(hardening.RoutePython)
					}
					sess.usage.Statements = 0
					if evals >= 64 && !strings.Contains(statement, "hardening_temp") {
						if _, _, err := sess.handle(workspaceRequestFrame{Action: "close", Connection: connID}); err != nil {
							return "", err
						}
						next, _, err := sess.handle(workspaceRequestFrame{Action: "connect", Root: publicRoot})
						if err != nil {
							return "", err
						}
						connID = next.Connection
						evals = 0
					}
					evals++
					execReply, _, err := sess.handle(workspaceRequestFrame{Action: "execute", Connection: connID, SQL: statement})
					if err != nil {
						return "", err
					}
					if execReply.Cursor == "" {
						return "", nil
					}
					var buf strings.Builder
					for {
						page, _, err := sess.handle(workspaceRequestFrame{Action: "fetch", Connection: connID, Cursor: execReply.Cursor, Count: 32})
						if err != nil {
							return buf.String(), err
						}
						for _, row := range page.Rows {
							parts := make([]string, len(row))
							for i, cell := range row {
								parts[i] = cell.Data
							}
							buf.WriteString(strings.Join(parts, "|"))
							buf.WriteByte('\n')
						}
						if page.Done {
							break
						}
					}
					return buf.String(), nil
				},
				VerifyAdmission:   verifyPythonAdmissionError,
				VerifyFileRefusal: verifyPythonFileRefusalError,
				VerifyMissing:     verifyPythonMissingOrAdmissionError,
				Close: func() error {
					closeErr := sess.closeConnections()
					_, _, stageErr := sess.settleAll(context.WithoutCancel(ctx), false, nil)
					sess.cancel()
					return errors.Join(closeErr, stageErr, dir.Close())
				},
			}, nil
		},
	}
}

func openSQLite3HardeningRoute(t *testing.T, onExecute func(hardening.RouteID)) hardeningtest.Route {
	t.Helper()
	return hardeningtest.Route{
		ID: hardening.RouteSQLite3,
		Open: func(ctx context.Context) (*hardeningtest.LiveConnection, error) {
			dir, _, broker, _, recordsOperand, _ := newHardeningFixture(t)
			open := func() (*shell.Reader, error) {
				return shell.OpenReader(ctx, shell.Invocation{
					Args:        []string{recordsOperand},
					Broker:      broker,
					Budget:      hardeningTestSource{},
					OperationID: "hardening-sqlite3",
				})
			}
			r, err := open()
			if err != nil {
				_ = dir.Close()
				return nil, err
			}
			evals := 0
			return &hardeningtest.LiveConnection{
				Route:         hardening.RouteSQLite3,
				RawConn:       r.Conn(),
				KnownGoodSQL:  "SELECT 19",
				WantKnownGood: "19\n",
				Eval: func(_ context.Context, statement string) (string, error) {
					if onExecute != nil {
						onExecute(hardening.RouteSQLite3)
					}
					if evals >= 64 && !strings.Contains(statement, "hardening_temp") {
						if err := r.Close(); err != nil {
							return "", err
						}
						next, err := open()
						if err != nil {
							return "", err
						}
						r = next
						evals = 0
					}
					evals++
					c, err := r.Execute(statement, shell.Parameters{})
					if err != nil {
						return "", err
					}
					return formatReaderCursor(c)
				},
				VerifyAdmission:   verifyPythonAdmissionError,
				VerifyFileRefusal: verifyPythonFileRefusalError,
				VerifyMissing:     verifyPythonMissingOrAdmissionError,
				Close:             func() error { return errors.Join(r.Close(), dir.Close()) },
			}, nil
		},
	}
}

func openSavedViewHardeningRoute(t *testing.T, onExecute func(hardening.RouteID)) hardeningtest.Route {
	t.Helper()
	return hardeningtest.Route{
		ID: hardening.RouteSavedView,
		Open: func(ctx context.Context) (*hardeningtest.LiveConnection, error) {
			dir, _, broker, operand, _, _ := newHardeningFixture(t)
			if res, err := shell.Run(ctx, shell.Invocation{
				Args:        []string{operand, "CREATE VIEW saved_val AS SELECT 19 AS v"},
				Broker:      broker,
				Budget:      hardeningTestSource{},
				OperationID: "seed-saved-view",
				Stdout:      io.Discard,
				Stderr:      io.Discard,
				AdmitWrite:  func(context.Context, shell.Write) error { return nil },
			}); err != nil || res.Status != 0 {
				_ = dir.Close()
				return nil, fmt.Errorf("seed saved view: %+v %w", res, err)
			}
			open := func() (*shell.Reader, error) {
				return shell.OpenReader(ctx, shell.Invocation{
					Args:        []string{operand},
					Broker:      broker,
					Budget:      hardeningTestSource{},
					OperationID: "hardening-saved-view",
				})
			}
			r, err := open()
			if err != nil {
				_ = dir.Close()
				return nil, err
			}
			evals := 0
			return &hardeningtest.LiveConnection{
				Route:         hardening.RouteSavedView,
				RawConn:       r.Conn(),
				KnownGoodSQL:  "SELECT v FROM saved_val",
				WantKnownGood: "19\n",
				Eval: func(_ context.Context, statement string) (string, error) {
					if onExecute != nil {
						onExecute(hardening.RouteSavedView)
					}
					if evals >= 64 && !strings.Contains(statement, "hardening_temp") {
						if err := r.Close(); err != nil {
							return "", err
						}
						next, err := open()
						if err != nil {
							return "", err
						}
						r = next
						evals = 0
					}
					evals++
					c, err := r.Execute(statement, shell.Parameters{})
					if err != nil {
						return "", err
					}
					return formatReaderCursor(c)
				},
				VerifyAdmission:   verifyPythonAdmissionError,
				VerifyFileRefusal: verifyPythonFileRefusalError,
				VerifyMissing:     verifyPythonMissingOrAdmissionError,
				Close:             func() error { return errors.Join(r.Close(), dir.Close()) },
			}, nil
		},
	}
}

// Combined F1/F2 proof across every active route in the authoritative catalog
// (sqlite3, python, saved_view), including live staged Python connections and
// hardening controls.
func TestF1F2CombinedActiveRoutesHardening(t *testing.T) {
	tables, err := hardeningtest.InternalTablesFromStore(t.Context(), filepath.Join(t.TempDir(), "internal.db"))
	testutil.FailErr(t, "enumerate initialized internal store", err)

	reg := hardeningtest.NewRegistry()
	observed := make(map[hardening.RouteID]bool)
	recordObserved := func(id hardening.RouteID) { observed[id] = true }

	sqlite3Route := openSQLite3HardeningRoute(t, recordObserved)
	pythonRoute := openPythonHardeningRoute(t, recordObserved)
	savedViewRoute := openSavedViewHardeningRoute(t, recordObserved)
	testutil.FailErr(t, "register sqlite3 route", reg.Register(sqlite3Route))
	testutil.FailErr(t, "register python route", reg.Register(pythonRoute))
	testutil.FailErr(t, "register saved_view route", reg.Register(savedViewRoute))

	expectedActive := hardeningtest.ActiveRouteIDs()
	routes, err := reg.RequireExactActive(expectedActive)
	testutil.FailErr(t, "require exact active route coverage", err)
	for _, route := range routes {
		t.Run(string(route.ID), func(t *testing.T) {
			if err := hardeningtest.VerifyRoute(t.Context(), route, tables, t.TempDir()); err != nil {
				t.Fatalf("F1/F2 verification failed: %v", err)
			}
		})
	}
	for _, id := range expectedActive {
		if !observed[id] {
			t.Fatalf("expected active route %q was not observed executing live", id)
		}
	}
	if len(observed) != len(expectedActive) {
		t.Fatalf("observed routes = %v, want exact active set %v", observed, expectedActive)
	}
}
