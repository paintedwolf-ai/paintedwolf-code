package history

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// viewReads runs a hook after each read of the compaction store.
type viewReads struct {
	Compaction
	afterView     func() error
	afterSnapshot func()
	stale         bool
}

func (c *viewReads) GetCompactionView(ctx context.Context, sessionID string) (*store.CompactionView, bool, error) {
	view, ok, err := c.Compaction.GetCompactionView(ctx, sessionID)
	if c.afterView != nil && err == nil {
		err = c.afterView()
	}
	return view, ok, err
}

func (c *viewReads) CompactionViewCurrent(ctx context.Context, sessionID string, ord int64, id string, seq int64) (bool, error) {
	current, err := c.Compaction.CompactionViewCurrent(ctx, sessionID, ord, id, seq)
	return current && !c.stale, err
}

func (c *viewReads) ReadHistorySnapshot(ctx context.Context, sessionID string, limit int) (store.HistorySnapshot, error) {
	snap, err := c.Compaction.ReadHistorySnapshot(ctx, sessionID, limit)
	snap.ViewCurrent = snap.ViewCurrent && !c.stale
	if hook := c.afterSnapshot; hook != nil {
		c.afterSnapshot = nil
		hook()
	}
	return snap, err
}

// measuredBudgets runs a hook while a request is being measured.
type measuredBudgets struct {
	fixedBudgets
	hook func()
}

func (b *measuredBudgets) RequestBudget(ctx context.Context, provider string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	if hook := b.hook; hook != nil {
		b.hook = nil
		hook()
	}
	return b.fixedBudgets.RequestBudget(ctx, provider, req)
}

// viewSession is a session whose requests can be interleaved with publications
// and with other readers of its history.
type viewSession struct {
	*testing.T
	svc     *Service
	sess    *api.Session
	reads   *viewReads
	budgets *measuredBudgets
	stored  *store.Repositories
	rows    []api.Message
}

func newViewSession(t *testing.T, body string, window int) *viewSession {
	t.Helper()
	cfg := compaction.DefaultCompactionConfig()
	svc, stored, sess := stableTurnSession(t, cfg)
	if window == 0 {
		window = cfg.ModelContextWindow
	}
	v := &viewSession{T: t, svc: svc, sess: sess, stored: stored, budgets: &measuredBudgets{fixedBudgets: fixedBudgets{window: window}}}
	v.rows = seedTurn(t, stored, sess.ID, 12, body)
	v.reads = &viewReads{Compaction: svc.compactionStore}
	svc.compactionStore = v.reads
	return v
}

func (v *viewSession) publish(generation int) {
	v.Helper()
	covered := v.rows[4*generation+1]
	id := fmt.Sprintf("summary-%d", generation)
	testutil.FailErr(v, "publish view", v.stored.Compaction.PutCompactionView(v.Context(), v.sess.ID, store.CompactionView{
		Generation: generation, CoveredThroughOrd: covered.Ord, CoveredThroughID: covered.ID, SourceSeq: v.rows[len(v.rows)-1].Seq,
		Continuation: &messageview.Continuation{
			Format: messageview.ContinuationFormat, ThroughOrd: covered.Ord, SummaryThroughOrd: covered.Ord,
			Window: v.svc.compactionConfig(v.Context(), v.sess).ModelContextWindow,
		},
		Messages: []api.Message{{ID: id, Role: api.MessageRoleAssistant, Content: id, ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: id}}}},
	}))
}

func (v *viewSession) load() []api.Message {
	v.Helper()
	history, err := v.svc.Reload(v.Context(), v.sess.ID, v.sess, "")
	testutil.FailErr(v, "load", err)
	return history
}

func (v *viewSession) fit(history []api.Message) (modelcall.CompletionRequest, error) {
	return v.svc.FitRequest(v.Context(), v.sess, history, requestFor(v.sess, "Standing instructions.", history), v.budgets, nil)
}

// send builds one request and requires that it records the summary it carries.
func (v *viewSession) send() modelcall.CompletionRequest {
	v.Helper()
	fitted, err := v.fit(v.load())
	testutil.FailErr(v, "fit", err)
	v.requireRecorded(fitted)
	return fitted
}

func (v *viewSession) requireRecorded(req modelcall.CompletionRequest) {
	v.Helper()
	carried := ""
	for _, row := range req.Messages {
		if messageview.IsCompactionSummary(row.ContentParts) {
			carried += strings.TrimPrefix(row.ID, "summary-")
		}
	}
	if carried == "" {
		carried = "0"
	}
	if recorded := fmt.Sprint(req.Debug.HistoryCut.Generation); carried != recorded {
		v.Errorf("the request carries summary %s and records generation %s", carried, recorded)
	}
}

// requireViewChange checks whether a request names the arrival of a new view.
func (v *viewSession) requireViewChange(name string, req modelcall.CompletionRequest, generation int) {
	v.Helper()
	named := []string{}
	if req.Provenance != nil {
		for _, receipt := range req.Provenance.Receipts {
			if receipt.Kind == modelcall.ReceiptSummaryPublished && !slices.Contains(named, receipt.Revision) {
				named = append(named, receipt.Revision)
			}
		}
	}
	want := []string{}
	if generation > 0 {
		want = append(want, fmt.Sprintf("gen:%d", generation))
	}
	if changed := req.Debug.HistoryCut.Change == cutoffViewChanged; changed != (generation > 0) || !slices.Equal(named, want) {
		v.Errorf("%s: change %q, receipts for %v, want %v", name, req.Debug.HistoryCut.Change, named, want)
	}
}

// requireWhole checks that every recorded row is carried or its omission named.
func (v *viewSession) requireWhole(req modelcall.CompletionRequest) {
	v.Helper()
	if slices.ContainsFunc(req.Messages, messageview.IsHistoryCoverageNotice) {
		return
	}
	for _, row := range v.rows {
		if !slices.ContainsFunc(req.Messages, func(m api.Message) bool { return m.ID == row.ID }) {
			v.Errorf("row %s is missing and nothing says so", row.ID)
		}
	}
}

// A request records the generation of the summary it carries, whenever another
// view is published while it is built.
func TestRequestRecordsTheViewItCarries(t *testing.T) {
	for read, fired := 1, true; fired; read++ {
		v := newViewSession(t, "recorded observation", 0)
		v.publish(1)
		v.send()
		fired = false
		left := read
		v.reads.afterView = func() error {
			if left--; left == 0 {
				fired = true
				v.publish(2)
			}
			return nil
		}
		first := v.send()
		v.reads.afterView = nil
		second := v.send()
		if !fired {
			if read == 1 {
				t.Fatal("the request read no view")
			}
			return
		}
		if first.Debug.HistoryCut.Generation == 1 {
			v.requireViewChange("the request before the new view", first, 0)
			v.requireViewChange("the request with the new view", second, 2)
		} else {
			v.requireViewChange("the request with the new view", first, 2)
			v.requireViewChange("the request after it", second, 0)
		}
	}
}

// Whoever only looks at a session's history changes nothing about its requests,
// on either side of a publication and also when the request must cut its rows.
func TestReadersLeaveTheRecordOfRequestsAlone(t *testing.T) {
	readers := map[string]func(*viewSession) error{
		"project": func(v *viewSession) error { _, err := v.svc.Project(v.Context(), v.sess); return err },
		"session context": func(v *viewSession) error {
			_, err := v.svc.SessionContext(v.Context(), v.sess.ID)
			return err
		},
	}
	for name, read := range readers {
		for size, window := range map[string]int{"whole": 0, "cut": 16_000} {
			body := "recorded observation"
			if window > 0 {
				body = strings.Repeat("recorded observation ", 300)
			}
			t.Run(name+" of a newer view during a request, "+size, func(t *testing.T) {
				v := newViewSession(t, body, window)
				v.publish(1)
				v.send()
				v.budgets.hook = func() {
					v.publish(2)
					testutil.FailErr(t, "read beside the request", read(v))
				}
				first := v.send()
				if window > 0 && first.Debug.HistoryCut.FitOrd == 0 {
					t.Fatal("the request was not cut")
				}
				v.requireViewChange("the request before the new view", first, 0)
				v.requireViewChange("the request with the new view", v.send(), 2)
				v.requireViewChange("the request after it", v.send(), 0)
			})
			t.Run(name+" of an older view after a request, "+size, func(t *testing.T) {
				v := newViewSession(t, body, window)
				v.publish(1)
				v.send()
				v.reads.afterSnapshot = func() {
					v.publish(2)
					v.requireViewChange("the request with the new view", v.send(), 2)
				}
				testutil.FailErr(t, "read across the request", read(v))
				v.requireViewChange("the request after it", v.send(), 0)
			})
		}
	}
}

// A view that cannot be read is not a missing view.
func TestRequestReturnsAFailedReadOfItsView(t *testing.T) {
	unreadable := errors.New("view unreadable")
	v := newViewSession(t, "recorded observation", 0)
	v.publish(1)
	history := v.load()
	v.reads.afterView = func() error { return unreadable }
	if _, err := v.fit(history); !errors.Is(err, unreadable) {
		t.Fatalf("fit with an unreadable view = %v", err)
	}
	if _, err := v.svc.ApplyView(t.Context(), v.sess, history); !errors.Is(err, unreadable) {
		t.Fatalf("join with an unreadable view = %v", err)
	}
	v.reads.afterView = nil
	v.send()
}

// Rows that continue a view are built again when the request cannot carry it.
func TestRequestWithoutItsViewCarriesTheWholeHistory(t *testing.T) {
	t.Run("no longer current", func(t *testing.T) {
		for name, load := range map[string]func(*viewSession) ([]api.Message, error){
			"joined rows":    func(v *viewSession) ([]api.Message, error) { return v.load(), nil },
			"rows beyond it": func(v *viewSession) ([]api.Message, error) { return v.svc.Load(v.Context(), v.sess) },
		} {
			t.Run(name, func(t *testing.T) {
				v := newViewSession(t, "recorded observation", 0)
				v.publish(1)
				history, err := load(v)
				testutil.FailErr(t, "load", err)
				v.reads.stale = true
				fitted, err := v.fit(history)
				testutil.FailErr(t, "fit", err)
				v.requireRecorded(fitted)
				v.requireWhole(fitted)
			})
		}
	})
	t.Run("not rendered", func(t *testing.T) {
		v := newViewSession(t, "recorded observation", 0)
		v.publish(1)
		history := v.load()
		v.publish(2)
		guidance.SetGuidanceRenderer(nil)
		t.Cleanup(guidancetestsetup.Install)
		fitted, err := v.fit(history)
		testutil.FailErr(t, "fit", err)
		v.requireRecorded(fitted)
		v.requireWhole(fitted)
		looked, err := v.svc.Project(t.Context(), v.sess)
		testutil.FailErr(t, "project", err)
		v.requireWhole(modelcall.CompletionRequest{Messages: looked})
	})
}
